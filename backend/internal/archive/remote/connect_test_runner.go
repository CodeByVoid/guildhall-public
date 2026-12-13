package remote

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"golang.org/x/crypto/ssh"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

var (
	errSSHHostKeyCaptured = errors.New("ssh host key captured")
	errSSHHostKeyMismatch = errors.New("ssh host key mismatch")
)

// TestConnection runs the ordered archive remote connectivity checks and stops at the first
// failure, marking subsequent checks skipped (Master Plan 7.14, 11.7, C22; WP-189):
//  1. DNS lookup (`dns` / `archive.check.dns`)
//  2. TCP & TLS (`tcp_tls` / `archive.check.tls`) OR SSH host key verification (`ssh_host_key` / `archive.check.hostkey`)
//  3. Authentication (`auth` / `archive.check.auth`)
//  4. Read access (`read` / `archive.check.read`, `git ls-remote`)
//  5. Write test (`write` / `archive.check.write`, push `refs/guildhall/connectivity-test/<ts>` and immediately delete it)
//
// When UseSaved is true and AuthKind is ssh_deploy_key, the first all-pass test pins the server's
// SSH host key into `archive_remote.host_key_pin`; subsequent tests fail at `ssh_host_key` if the
// server presents a different key. Every run records a hash-chained `archive.test` audit row with
// zero secret material.
func (s *Service) TestConnection(ctx context.Context, in TestInput) (TestResult, error) {
	if in.Draft != nil {
		defer in.Draft.Token.Zero()
	}
	if isMobileOrH5Client(in.ClientKind) {
		return TestResult{}, newError(ErrDesktopRequired, "testing the archive remote requires a desktop client", nil)
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" && s.policy != nil {
		return TestResult{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if err := s.requireManageActor(ctx, actor); err != nil {
		return TestResult{}, err
	}
	if actor == "" {
		actor = "system"
	}

	if !s.testRunning.CompareAndSwap(false, true) {
		return TestResult{}, newError(ErrTestRunning, "an archive remote connectivity test is already running", nil)
	}
	defer s.testRunning.Store(false)

	var (
		rawURL     string
		authKind   AuthKind
		layout     Layout
		hostKeyPin string
		secret     secrets.Secret
		saved      *Remote
	)
	if in.UseSaved || in.Draft == nil {
		var err error
		saved, err = s.Get(ctx)
		if err != nil {
			return TestResult{}, err
		}
		if saved == nil {
			return TestResult{}, newError(ErrNotFound, "archive remote is not configured", nil)
		}
		rawURL = saved.URL
		authKind = saved.AuthKind
		layout = saved.Layout
		hostKeyPin = saved.HostKeyPin
		if saved.SecretRef != "" {
			secret, err = s.loadSecret(ctx, saved.SecretRef)
			if err != nil {
				return TestResult{}, err
			}
			defer secret.Zero()
		}
	} else {
		rawURL = strings.TrimSpace(in.Draft.URL)
		authKind = in.Draft.AuthKind
		if strings.Contains(rawURL, "{project}") {
			layout = LayoutRepoPerProject
		} else {
			layout = LayoutSingleRepo
		}
		switch authKind {
		case AuthHTTPSToken:
			if !in.Draft.Token.IsEmpty() {
				raw := in.Draft.Token.Bytes()
				secret = secrets.NewSecretBytes(raw)
				secrets.ZeroBytes(raw)
				defer secret.Zero()
			} else if cur, gerr := s.Get(ctx); gerr == nil && cur != nil && cur.AuthKind == AuthHTTPSToken && cur.SecretRef != "" {
				if sec, serr := s.loadSecret(ctx, cur.SecretRef); serr == nil {
					secret = sec
					defer secret.Zero()
				}
			}
		case AuthSSHDeployKey:
			if cur, gerr := s.Get(ctx); gerr == nil && cur != nil && cur.AuthKind == AuthSSHDeployKey {
				hostKeyPin = cur.HostKeyPin
				if cur.SecretRef != "" {
					if sec, serr := s.loadSecret(ctx, cur.SecretRef); serr == nil {
						secret = sec
						defer secret.Zero()
					}
				}
			}
		}
	}

	// Resolve {project} URL template if repo_per_project.
	testURL := rawURL
	if layout == LayoutRepoPerProject || strings.Contains(testURL, "{project}") {
		slug := strings.TrimSpace(in.ProjectSlug)
		if slug == "" {
			slug = s.pickTestProjectSlug(ctx)
		}
		testURL = ExpandRepoURL(testURL, slug)
	}

	startedAt := s.now().UTC().UnixMilli()
	testID := "tst_" + ulid.Make().String()

	parsed, parseErr := parseGitURL(testURL)
	transportKey := CheckTLS
	if authKind == AuthSSHDeployKey || (parseErr == nil && parsed.IsSSH) {
		transportKey = CheckHostKey
	}

	res := TestResult{
		TestID:    testID,
		State:     TestFailed,
		StartedAt: startedAt,
	}

	finish := func(passed bool, summary string, observedHostKey ssh.PublicKey) TestResult {
		ended := s.now().UTC().UnixMilli()
		res.EndedAt = &ended
		if passed {
			res.State = TestPassed
		} else {
			res.State = TestFailed
		}
		res.Summary = secrets.ScrubString(summary, secret)
		// Ensure every check ErrorText is scrubbed before persisting or returning.
		for i := range res.Checks {
			res.Checks[i].ErrorText = secrets.ScrubString(res.Checks[i].ErrorText, secret)
		}

		// Pin SSH host key on first successful saved-remote test (WP-189 Acceptance (b)).
		pinnedNow := false
		var newPin string
		if passed && saved != nil && transportKey == CheckHostKey && strings.TrimSpace(saved.HostKeyPin) == "" && observedHostKey != nil {
			newPin = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(observedHostKey)))
			pinnedNow = true
			for i := range res.Checks {
				if res.Checks[i].Key == CheckHostKey {
					if res.Checks[i].Facts == nil {
						res.Checks[i].Facts = map[string]string{}
					}
					res.Checks[i].Facts["pinned"] = "true"
				}
			}
		}

		if saved != nil {
			s.persistTestResult(ctx, actor, saved, res, newPin, pinnedNow)
		} else {
			s.recordTestAuditBestEffort(ctx, actor, testURL, authKind, res, false)
		}
		return res
	}

	appendSkipped := func(keys ...string) {
		for _, k := range keys {
			res.Checks = append(res.Checks, TestCheck{
				Key:   k,
				State: CheckSkipped,
				Facts: map[string]string{"i18n_key": i18nKeyForCheck(k)},
			})
		}
	}

	if parseErr != nil {
		res.Checks = append(res.Checks, TestCheck{
			Key:       CheckDNS,
			State:     CheckFail,
			ErrorText: parseErr.Error(),
			Facts:     map[string]string{"i18n_key": I18nCheckDNS},
		})
		appendSkipped(transportKey, CheckAuth, CheckRead, CheckWrite)
		return finish(false, parseErr.Error(), nil), nil
	}

	// Step 1: DNS lookup
	t0 := time.Now()
	if !parsed.IsLocal && parsed.Host != "" && net.ParseIP(parsed.Host) == nil {
		addrs, derr := s.lookupHost(ctx, parsed.Host)
		if derr != nil || len(addrs) == 0 {
			errText := "DNS lookup returned no addresses"
			if derr != nil {
				errText = derr.Error()
			}
			res.Checks = append(res.Checks, TestCheck{
				Key:        CheckDNS,
				State:      CheckFail,
				ErrorText:  errText,
				DurationMs: time.Since(t0).Milliseconds(),
				Facts:      map[string]string{"i18n_key": I18nCheckDNS, "host": parsed.Host},
			})
			appendSkipped(transportKey, CheckAuth, CheckRead, CheckWrite)
			return finish(false, "DNS lookup failed: "+errText, nil), nil
		}
	}
	res.Checks = append(res.Checks, TestCheck{
		Key:        CheckDNS,
		State:      CheckPass,
		DurationMs: time.Since(t0).Milliseconds(),
		Facts:      map[string]string{"i18n_key": I18nCheckDNS, "host": parsed.Host},
	})

	// Step 2: TCP & TLS OR SSH host key verification
	t1 := time.Now()
	var observedHostKey ssh.PublicKey
	if transportKey == CheckHostKey {
		if !parsed.IsLocal {
			pubKey, herr := s.probeSSHHostKey(ctx, parsed, hostKeyPin)
			if herr != nil {
				facts := map[string]string{"i18n_key": I18nCheckHostKey}
				if pubKey != nil {
					facts["fingerprint"] = ssh.FingerprintSHA256(pubKey)
					facts["key_type"] = pubKey.Type()
				}
				if hostKeyPin != "" {
					facts["expected_fingerprint"] = fingerprintForPin(hostKeyPin)
				}
				res.Checks = append(res.Checks, TestCheck{
					Key:        CheckHostKey,
					State:      CheckFail,
					ErrorText:  herr.Error(),
					DurationMs: time.Since(t1).Milliseconds(),
					Facts:      facts,
				})
				appendSkipped(CheckAuth, CheckRead, CheckWrite)
				return finish(false, "SSH host key check failed: "+herr.Error(), nil), nil
			}
			observedHostKey = pubKey
		}
		facts := map[string]string{"i18n_key": I18nCheckHostKey}
		if observedHostKey != nil {
			facts["fingerprint"] = ssh.FingerprintSHA256(observedHostKey)
			facts["key_type"] = observedHostKey.Type()
			if hostKeyPin != "" {
				facts["pinned"] = "true"
			} else {
				facts["pinned"] = "pending_confirmation"
			}
		}
		res.Checks = append(res.Checks, TestCheck{
			Key:        CheckHostKey,
			State:      CheckPass,
			DurationMs: time.Since(t1).Milliseconds(),
			Facts:      facts,
		})
	} else {
		if !parsed.IsLocal {
			if terr := s.probeTCPTLS(ctx, parsed); terr != nil {
				res.Checks = append(res.Checks, TestCheck{
					Key:        CheckTLS,
					State:      CheckFail,
					ErrorText:  terr.Error(),
					DurationMs: time.Since(t1).Milliseconds(),
					Facts:      map[string]string{"i18n_key": I18nCheckTLS, "scheme": parsed.Scheme},
				})
				appendSkipped(CheckAuth, CheckRead, CheckWrite)
				return finish(false, "TCP/TLS check failed: "+terr.Error(), nil), nil
			}
		}
		res.Checks = append(res.Checks, TestCheck{
			Key:        CheckTLS,
			State:      CheckPass,
			DurationMs: time.Since(t1).Milliseconds(),
			Facts:      map[string]string{"i18n_key": I18nCheckTLS, "scheme": parsed.Scheme},
		})
	}

	// Step 3: Authentication
	t2 := time.Now()
	if !parsed.IsLocal {
		if aerr := s.probeAuth(ctx, parsed, authKind, secret, observedHostKey); aerr != nil {
			errText := secrets.ScrubString(aerr.Error(), secret)
			res.Checks = append(res.Checks, TestCheck{
				Key:        CheckAuth,
				State:      CheckFail,
				ErrorText:  errText,
				DurationMs: time.Since(t2).Milliseconds(),
				Facts:      map[string]string{"i18n_key": I18nCheckAuth, "auth_kind": string(authKind)},
			})
			appendSkipped(CheckRead, CheckWrite)
			return finish(false, "Authentication failed: "+errText, nil), nil
		}
	}
	res.Checks = append(res.Checks, TestCheck{
		Key:        CheckAuth,
		State:      CheckPass,
		DurationMs: time.Since(t2).Milliseconds(),
		Facts:      map[string]string{"i18n_key": I18nCheckAuth, "auth_kind": string(authKind)},
	})

	// Prepare ephemeral secure Git auth environment for Steps 4 (read) and 5 (write).
	knownHostsLine := ""
	if transportKey == CheckHostKey && observedHostKey != nil {
		knownHostsLine = formatKnownHostsLine(parsed.Host, parsed.Port, observedHostKey)
	} else if transportKey == CheckHostKey && hostKeyPin != "" {
		if kh, ok := formatKnownHostsFromPin(parsed.Host, parsed.Port, hostKeyPin); ok {
			knownHostsLine = kh
		}
	}
	ae, err := s.prepareGitAuth(authKind, secret, knownHostsLine)
	if err != nil {
		errText := secrets.ScrubString(err.Error(), secret)
		res.Checks = append(res.Checks, TestCheck{
			Key:       CheckRead,
			State:     CheckFail,
			ErrorText: errText,
			Facts:     map[string]string{"i18n_key": I18nCheckRead},
		})
		appendSkipped(CheckWrite)
		return finish(false, "Prepare git auth failed: "+errText, nil), nil
	}
	defer ae.cleanup()

	// Step 4: Read (git ls-remote)
	t3 := time.Now()
	if _, rerr := s.runGit(ctx, "", ae, secret, "ls-remote", testURL); rerr != nil {
		errText := secrets.ScrubString(rerr.Error(), secret)
		res.Checks = append(res.Checks, TestCheck{
			Key:        CheckRead,
			State:      CheckFail,
			ErrorText:  errText,
			DurationMs: time.Since(t3).Milliseconds(),
			Facts:      map[string]string{"i18n_key": I18nCheckRead},
		})
		appendSkipped(CheckWrite)
		return finish(false, "Read check (git ls-remote) failed: "+errText, nil), nil
	}
	res.Checks = append(res.Checks, TestCheck{
		Key:        CheckRead,
		State:      CheckPass,
		DurationMs: time.Since(t3).Milliseconds(),
		Facts:      map[string]string{"i18n_key": I18nCheckRead},
	})

	// Step 5: Write test (push refs/guildhall/connectivity-test/<ts> and immediately delete it)
	t4 := time.Now()
	if werr := s.runWriteProbe(ctx, testURL, ae, secret); werr != nil {
		errText := secrets.ScrubString(werr.Error(), secret)
		res.Checks = append(res.Checks, TestCheck{
			Key:        CheckWrite,
			State:      CheckFail,
			ErrorText:  errText,
			DurationMs: time.Since(t4).Milliseconds(),
			Facts:      map[string]string{"i18n_key": I18nCheckWrite},
		})
		return finish(false, "Write test failed: "+errText, nil), nil
	}
	res.Checks = append(res.Checks, TestCheck{
		Key:        CheckWrite,
		State:      CheckPass,
		DurationMs: time.Since(t4).Milliseconds(),
		Facts: map[string]string{
			"i18n_key":          I18nCheckWrite,
			"probe_ref_deleted": "true",
		},
	})

	return finish(true, "All archive remote connectivity checks passed", observedHostKey), nil
}

func (s *Service) probeTCPTLS(ctx context.Context, parsed parsedGitURL) error {
	addr := net.JoinHostPort(parsed.Host, parsed.Port)
	conn, err := s.dial(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("TCP dial %s failed: %w", addr, err)
	}
	if parsed.Scheme != "https" {
		_ = conn.Close()
		return nil
	}

	var tlsCfg *tls.Config
	if tr, ok := s.httpClient.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
		tlsCfg = tr.TLSClientConfig.Clone()
	} else {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if tlsCfg.ServerName == "" {
		tlsCfg.ServerName = parsed.Host
	}
	tconn := tls.Client(conn, tlsCfg)
	if err := tconn.HandshakeContext(ctx); err != nil {
		_ = tconn.Close()
		return fmt.Errorf("TLS handshake with %s failed: %w", parsed.Host, err)
	}
	_ = tconn.Close()
	return nil
}

// probeSSHHostKey dials the SSH server, runs key exchange to capture the server's host public key,
// verifies it against hostKeyPin (when pinned), and stops cleanly before user authentication so
// Step 2 (ssh_host_key) is completely decoupled from Step 3 (auth).
func (s *Service) probeSSHHostKey(ctx context.Context, parsed parsedGitURL, hostKeyPin string) (ssh.PublicKey, error) {
	addr := net.JoinHostPort(parsed.Host, parsed.Port)
	conn, err := s.dial(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("SSH TCP dial %s failed: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	}

	var (
		captured    ssh.PublicKey
		mismatchErr error
	)
	cfg := &ssh.ClientConfig{
		User: parsed.User,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			captured = key
			if strings.TrimSpace(hostKeyPin) != "" && !hostKeyMatchesPin(key, hostKeyPin) {
				mismatchErr = fmt.Errorf("%w: expected %s, server presented %s",
					errSSHHostKeyMismatch, fingerprintForPin(hostKeyPin), ssh.FingerprintSHA256(key))
				return mismatchErr
			}
			return errSSHHostKeyCaptured
		},
		Timeout: 10 * time.Second,
	}

	c, _, _, handErr := ssh.NewClientConn(conn, addr, cfg)
	if c != nil {
		_ = c.Close()
	}
	if mismatchErr != nil {
		return captured, mismatchErr
	}
	if captured != nil && errors.Is(handErr, errSSHHostKeyCaptured) {
		return captured, nil
	}
	if handErr != nil {
		return captured, fmt.Errorf("SSH handshake with %s failed: %w", addr, handErr)
	}
	if captured == nil {
		return nil, fmt.Errorf("SSH server at %s presented no host key", addr)
	}
	return captured, nil
}

func (s *Service) probeAuth(
	ctx context.Context,
	parsed parsedGitURL,
	authKind AuthKind,
	secret secrets.Secret,
	hostKey ssh.PublicKey,
) error {
	switch authKind {
	case AuthSSHDeployKey:
		if secret.IsEmpty() {
			return errors.New("SSH deploy key is not configured")
		}
		rawKey := secret.Bytes()
		signer, err := ssh.ParsePrivateKey(rawKey)
		secrets.ZeroBytes(rawKey)
		if err != nil {
			return fmt.Errorf("parse SSH deploy key: %w", err)
		}

		addr := net.JoinHostPort(parsed.Host, parsed.Port)
		conn, err := s.dial(ctx, "tcp", addr)
		if err != nil {
			return fmt.Errorf("SSH dial %s: %w", addr, err)
		}
		if deadline, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(deadline)
		} else {
			_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
		}

		hkCallback := ssh.InsecureIgnoreHostKey()
		if hostKey != nil {
			hkCallback = ssh.FixedHostKey(hostKey)
		}
		cfg := &ssh.ClientConfig{
			User:            parsed.User,
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: hkCallback,
			Timeout:         10 * time.Second,
		}
		c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("SSH authentication rejected: %w", err)
		}
		client := ssh.NewClient(c, chans, reqs)
		_ = client.Close()
		return nil

	case AuthHTTPSToken:
		if secret.IsEmpty() {
			return errors.New("HTTPS token is not configured")
		}
		probeURL := strings.TrimRight(parsed.Raw, "/") + "/info/refs?service=git-upload-pack"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
		if err != nil {
			return fmt.Errorf("build HTTPS auth probe request: %w", err)
		}
		credPair := "x-access-token:" + secret.Value()
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(credPair)))
		req.Header.Set("User-Agent", "git/guildhall-archive")

		resp, err := s.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("HTTPS auth probe request failed: %w", err)
		}
		defer func() {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}()
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("HTTPS token rejected (HTTP %d)", resp.StatusCode)
		case http.StatusOK:
			return nil
		default:
			// Non-auth HTTP errors (e.g. 404 repo missing) defer to Step 4 (Read).
			return nil
		}

	default:
		return fmt.Errorf("unsupported auth_kind %q", authKind)
	}
}

func (s *Service) runWriteProbe(ctx context.Context, repoURL string, ae *gitAuthEnv, secret secrets.Secret) error {
	scratch, cleanupScratch, err := s.makeScratchDir("arctest")
	if err != nil {
		return err
	}
	defer cleanupScratch()

	testRef := fmt.Sprintf("refs/guildhall/connectivity-test/%d", s.now().UTC().UnixMilli())
	if _, err := s.runGit(ctx, scratch, ae, secret, "init", "-q"); err != nil {
		return fmt.Errorf("git init scratch: %w", err)
	}
	if _, err := s.runGit(ctx, scratch, ae, secret, "commit", "--allow-empty", "-m", "guildhall archive connectivity test"); err != nil {
		return fmt.Errorf("git commit probe: %w", err)
	}
	if _, err := s.runGit(ctx, scratch, ae, secret, "push", repoURL, "HEAD:"+testRef); err != nil {
		return fmt.Errorf("push test ref %s failed: %w", testRef, err)
	}
	if _, err := s.runGit(context.WithoutCancel(ctx), scratch, ae, secret, "push", repoURL, ":"+testRef); err != nil {
		return fmt.Errorf("delete test ref %s failed: %w", testRef, err)
	}
	return nil
}

func (s *Service) pickTestProjectSlug(ctx context.Context) string {
	var nameOrID string
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(name, ''), id) FROM project ORDER BY COALESCE(created_at, 0) ASC, id ASC LIMIT 1`).Scan(&nameOrID)
	})
	if strings.TrimSpace(nameOrID) == "" {
		return "connectivity-test"
	}
	return ProjectSlug(nameOrID)
}

func (s *Service) persistTestResult(ctx context.Context, actor string, saved *Remote, tr TestResult, newHostKeyPin string, pinnedNow bool) {
	raw, err := json.Marshal(tr)
	if err != nil {
		s.logger.Warn("archive/remote: marshal test result failed", "err", err)
		return
	}
	newStatus := StatusFailing
	if tr.Passed() {
		newStatus = StatusOK
	}
	hostKeyPin := saved.HostKeyPin
	if newHostKeyPin != "" {
		hostKeyPin = newHostKeyPin
	}
	testedAt := tr.StartedAt
	if tr.EndedAt != nil {
		testedAt = *tr.EndedAt
	}

	txErr := s.store.Tx(ctx, func(w *store.Writer) error {
		_, uerr := w.ExecContext(ctx, `
			UPDATE archive_remote
			   SET status = ?, host_key_pin = ?, last_test_at = ?, last_test_result = ?, updated_at = ?
			 WHERE id = 1`,
			string(newStatus), nullableString(hostKeyPin), testedAt, string(raw), testedAt,
		)
		if uerr != nil {
			return fmt.Errorf("archive/remote: persist test result: %w", uerr)
		}
		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:   actor,
			Action:  AuditArchiveTest,
			Target:  "archive_remote",
			Details: testAuditDetails(saved.URL, saved.AuthKind, tr, pinnedNow),
		}); err != nil {
			return err
		}
		if err := s.appendTestCompletedTx(ctx, w, tr); err != nil {
			return err
		}
		return s.appendStorageStatusTx(ctx, w, newStatus, saved.LastPushAt, saved.LagSeconds)
	})
	if txErr != nil {
		s.logger.Warn("archive/remote: persist test result tx failed", "err", txErr)
		return
	}
	if s.audit != nil {
		if _, isTx := s.audit.(TxAuditSink); !isTx {
			s.recordTestAuditBestEffort(ctx, actor, saved.URL, saved.AuthKind, tr, pinnedNow)
		}
	}
}

func (s *Service) recordTestAuditBestEffort(ctx context.Context, actor, rawURL string, authKind AuthKind, tr TestResult, pinnedNow bool) {
	s.recordAuditBestEffort(ctx, AuditEvent{
		Actor:   actor,
		Action:  AuditArchiveTest,
		Target:  "archive_remote",
		Details: testAuditDetails(rawURL, authKind, tr, pinnedNow),
	})
}

func testAuditDetails(rawURL string, authKind AuthKind, tr TestResult, pinnedNow bool) map[string]any {
	checkStates := make([]map[string]any, 0, len(tr.Checks))
	for _, c := range tr.Checks {
		entry := map[string]any{
			"key":         c.Key,
			"state":       string(c.State),
			"duration_ms": c.DurationMs,
		}
		if c.ErrorText != "" {
			entry["error"] = c.ErrorText
		}
		if fp := c.Facts["fingerprint"]; fp != "" {
			entry["host_key_fingerprint"] = fp
		}
		checkStates = append(checkStates, entry)
	}
	return map[string]any{
		"test_id":         tr.TestID,
		"url":             rawURL,
		"auth_kind":       string(authKind),
		"passed":          tr.Passed(),
		"summary":         tr.Summary,
		"host_key_pinned": pinnedNow,
		"checks":          checkStates,
	}
}

// --- Ephemeral Git auth environment (zero secrets in URLs, argv, or logs) ---

type gitAuthEnv struct {
	env       []string
	tempFiles []string
}

func (a *gitAuthEnv) cleanup() {
	if a == nil {
		return
	}
	for _, p := range a.tempFiles {
		_ = os.Remove(p)
	}
}

func (s *Service) prepareGitAuth(authKind AuthKind, secret secrets.Secret, knownHostsLine string) (*gitAuthEnv, error) {
	ae := &gitAuthEnv{
		env: append(os.Environ(),
			"GIT_TERMINAL_PROMPT=0",
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=credential.helper",
			"GIT_CONFIG_VALUE_0=",
			"GIT_AUTHOR_NAME=Guild Hall Archive",
			"GIT_AUTHOR_EMAIL=archive@guildhall.local",
			"GIT_COMMITTER_NAME=Guild Hall Archive",
			"GIT_COMMITTER_EMAIL=archive@guildhall.local",
		),
	}
	if s.gitCAFile != "" {
		ae.env = append(ae.env, "GIT_SSL_CAINFO="+s.gitCAFile)
	}
	if secret.IsEmpty() {
		return ae, nil
	}

	switch authKind {
	case AuthSSHDeployKey:
		keyFile, err := os.CreateTemp("", ".gh-archive-key-*")
		if err != nil {
			return nil, fmt.Errorf("archive/remote: create ssh key temp file: %w", err)
		}
		keyPath := keyFile.Name()
		ae.tempFiles = append(ae.tempFiles, keyPath)
		if err := keyFile.Chmod(0o600); err != nil {
			_ = keyFile.Close()
			ae.cleanup()
			return nil, err
		}
		raw := secret.Bytes()
		_, werr := keyFile.Write(raw)
		secrets.ZeroBytes(raw)
		cerr := keyFile.Close()
		if werr != nil || cerr != nil {
			ae.cleanup()
			return nil, errors.Join(werr, cerr)
		}

		sshCmd := fmt.Sprintf("ssh -i %s -o IdentitiesOnly=yes -o BatchMode=yes -o GlobalKnownHostsFile=/dev/null", shellQuote(keyPath))
		if strings.TrimSpace(knownHostsLine) != "" {
			khFile, err := os.CreateTemp("", ".gh-archive-known-hosts-*")
			if err != nil {
				ae.cleanup()
				return nil, err
			}
			khPath := khFile.Name()
			ae.tempFiles = append(ae.tempFiles, khPath)
			_, werr := khFile.WriteString(strings.TrimRight(knownHostsLine, "\n") + "\n")
			cerr := khFile.Close()
			if werr != nil || cerr != nil {
				ae.cleanup()
				return nil, errors.Join(werr, cerr)
			}
			sshCmd += fmt.Sprintf(" -o StrictHostKeyChecking=yes -o UserKnownHostsFile=%s", shellQuote(khPath))
		} else {
			sshCmd += " -o StrictHostKeyChecking=accept-new"
		}
		ae.env = append(ae.env, "GIT_SSH_COMMAND="+sshCmd)

	case AuthHTTPSToken:
		askFile, err := os.CreateTemp("", ".gh-archive-askpass-*")
		if err != nil {
			return nil, fmt.Errorf("archive/remote: create askpass script: %w", err)
		}
		askPath := askFile.Name()
		ae.tempFiles = append(ae.tempFiles, askPath)
		script := "#!/bin/sh\ncase \"$1\" in\n*Username*) printf '%s\\n' 'x-access-token' ;;\n*) printf '%s\\n' \"$GUILDHALL_ARCHIVE_TOKEN\" ;;\nesac\n"
		if _, err := askFile.WriteString(script); err != nil {
			_ = askFile.Close()
			ae.cleanup()
			return nil, err
		}
		if err := askFile.Chmod(0o700); err != nil {
			_ = askFile.Close()
			ae.cleanup()
			return nil, err
		}
		if err := askFile.Close(); err != nil {
			ae.cleanup()
			return nil, err
		}
		ae.env = append(ae.env,
			"GIT_ASKPASS="+askPath,
			"GUILDHALL_ARCHIVE_TOKEN="+secret.Value(),
		)
	}
	return ae, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func (s *Service) runGit(ctx context.Context, dir string, ae *gitAuthEnv, secret secrets.Secret, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, s.gitBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if ae != nil {
		cmd.Env = ae.env
	}
	out, err := cmd.CombinedOutput()
	scrubbed := secrets.ScrubString(strings.TrimSpace(string(out)), secret)
	if err != nil {
		if scrubbed != "" {
			return scrubbed, fmt.Errorf("git %s: %s (%w)", args[0], scrubbed, err)
		}
		return scrubbed, fmt.Errorf("git %s: %w", args[0], err)
	}
	return scrubbed, nil
}
