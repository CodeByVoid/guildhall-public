package devaccounts

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

var (
	errSSHHostKeyCaptured = errors.New("ssh host key captured")
	errSSHHostKeyMismatch = errors.New("ssh host key mismatch")
)

// RegisterScheduledHandlers registers the nightly `devinfo_access_drift` job on reg (Dev Plan §21.17, WP-192).
func (s *Service) RegisterScheduledHandlers(reg ScheduleRegistrar) error {
	if reg == nil {
		return nil
	}
	return reg.RegisterHandler(SchedulerJobAccessDrift, func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.CheckTeamMirrorDrift(ctx)
		return err
	})
}

// GetDevinfoRemote returns the configured devinfo repository remote without secrets (WP-192).
func (s *Service) GetDevinfoRemote(ctx context.Context, actorID string) (*DevinfoRemote, error) {
	if err := s.authorizeView(ctx, actorID); err != nil {
		return nil, err
	}
	return s.loadRemote(ctx)
}

// IsTeamMirrorEnabled reports whether the optional GitHub team mirror is currently enabled
// (used by WP-194 checklist detectors to automatically mark the GitHub team step skipped when off).
func (s *Service) IsTeamMirrorEnabled(ctx context.Context) (bool, TeamMirror, error) {
	r, err := s.loadRemote(ctx)
	if err != nil {
		return false, TeamMirror{}, err
	}
	if r == nil || !r.TeamMirror.Enabled || strings.TrimSpace(r.TeamMirror.Team) == "" {
		return false, TeamMirror{}, nil
	}
	return true, r.TeamMirror, nil
}

// SaveDevinfoRemote validates and saves the devinfo repository remote configuration (super_admin only).
// Write-only tokens and generated SSH deploy keys are stored strictly via internal/secrets; no secret
// value is ever written to JSON state, RPC responses, logs, or audit rows (WP-192, §21.16).
func (s *Service) SaveDevinfoRemote(ctx context.Context, in SaveDevinfoRemoteInput) (*DevinfoRemote, error) {
	defer in.Token.Zero()

	if isMobileOrH5Client(in.ClientKind) {
		return nil, newError(ErrDesktopRequired, "saving devinfo remote requires a desktop client", nil)
	}
	if err := s.authorizeSuperAdmin(ctx, in.ActorID); err != nil {
		return nil, err
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}

	rawURL := strings.TrimSpace(in.URL)
	if !in.AuthKind.Valid() {
		return nil, newFieldError(ErrInvalidArgument, fmt.Sprintf("invalid auth_kind %q", in.AuthKind), FieldError{
			Field:   "auth_kind",
			Reason:  "invalid_enum",
			Message: "auth_kind must be ssh_deploy_key or https_token",
		})
	}
	parsed, err := parseDevinfoGitURL(rawURL)
	if err != nil {
		return nil, err
	}
	if in.AuthKind == AuthSSHDeployKey && !parsed.IsSSH && !parsed.IsLocal {
		return nil, newFieldError(ErrURLInvalid, "ssh_deploy_key requires an ssh:// or scp-style Git URL", FieldError{
			Field:   "url",
			Reason:  ReasonURLInvalid,
			Message: "ssh_deploy_key requires an ssh:// or git@host:path URL",
		})
	}
	if in.AuthKind == AuthHTTPSToken && parsed.Scheme != "https" && parsed.Scheme != "http" {
		return nil, newFieldError(ErrURLInvalid, "https_token requires an https:// (or local test http://) Git URL", FieldError{
			Field:   "url",
			Reason:  ReasonURLInvalid,
			Message: "https_token requires an https:// Git URL",
		})
	}

	existing, err := s.loadRemote(ctx)
	if err != nil {
		return nil, err
	}
	if existing != nil && in.ExpectedVersion > 0 && in.ExpectedVersion != existing.Version {
		return nil, &Error{
			Sentinel:      ErrVersionConflict,
			Code:          connect.CodeAborted,
			Reason:        ReasonVersionConflict,
			Message:       fmt.Sprintf("devinfo remote version conflict: expected %d, current %d", in.ExpectedVersion, existing.Version),
			CurrentEntity: DevinfoRemoteToProto(existing),
		}
	}

	mirror := TeamMirror{
		Enabled: in.TeamMirror.Enabled,
		Org:     strings.TrimSpace(in.TeamMirror.Org),
		Team:    strings.TrimSpace(in.TeamMirror.Team),
	}
	if mirror.Enabled && (mirror.Org == "" || mirror.Team == "") {
		return nil, newFieldError(ErrInvalidArgument, "team mirror requires both org and team slug when enabled", FieldError{
			Field:   "team_mirror",
			Reason:  "required",
			Message: "org and team are required when team_mirror.enabled is true",
		})
	}

	hostKind := strings.ToLower(strings.TrimSpace(in.HostKind))
	if hostKind == "" {
		hostKind = inferHostKind(parsed.Host)
	}

	var (
		secretRef     string
		secretSet     bool
		sshPublicKey  string
		hostKeyPin    string
		secretChanged bool
	)
	if existing != nil {
		secretRef = existing.SecretRef
		secretSet = existing.SecretSet
		sshPublicKey = existing.SSHPublicKey
		hostKeyPin = existing.HostKeyPin
	}

	switch in.AuthKind {
	case AuthHTTPSToken:
		sshPublicKey = ""
		if in.TokenProvided && !in.Token.IsEmpty() {
			if s.secrets == nil {
				return nil, newError(ErrInvalidArgument, "secrets store is not configured", nil)
			}
			if err := s.secrets.Put(ctx, SecretRefDevinfoHTTPSToken, in.Token); err != nil {
				return nil, fmt.Errorf("devaccounts: store devinfo https token: %w", err)
			}
			secretRef = SecretRefDevinfoHTTPSToken
			secretSet = true
			secretChanged = true
		} else if existing == nil || existing.AuthKind != AuthHTTPSToken || !existing.SecretSet {
			return nil, newFieldError(ErrSecretRequired, "an HTTPS token is required for https_token authentication", FieldError{
				Field:   "token",
				Reason:  ReasonSecretRequired,
				Message: "token is required for https_token authentication",
			})
		}

	case AuthSSHDeployKey:
		needGen := in.GenerateSSHKey || existing == nil || existing.AuthKind != AuthSSHDeployKey || !existing.SecretSet
		if needGen {
			if s.secrets == nil {
				return nil, newError(ErrInvalidArgument, "secrets store is not configured", nil)
			}
			priv, pubLine, gerr := generateEd25519DeployKey()
			if gerr != nil {
				return nil, gerr
			}
			defer priv.Zero()
			if err := s.secrets.Put(ctx, SecretRefDevinfoSSHKey, priv); err != nil {
				return nil, fmt.Errorf("devaccounts: store devinfo ssh deploy key: %w", err)
			}
			secretRef = SecretRefDevinfoSSHKey
			secretSet = true
			sshPublicKey = pubLine
			secretChanged = true
		}
	}

	if in.ConfirmHostKey != nil {
		hostKeyPin = strings.TrimSpace(*in.ConfirmHostKey)
	}

	nowMs := s.now().UTC().UnixMilli()
	var nextVersion int64 = 1
	if existing != nil {
		nextVersion = existing.Version + 1
	}

	updated := DevinfoRemote{
		URL:                rawURL,
		HostKind:           hostKind,
		AuthKind:           in.AuthKind,
		SecretRef:          secretRef,
		SecretSet:          secretSet,
		SSHPublicKey:       sshPublicKey,
		HostKeyPin:         hostKeyPin,
		HostKeyFingerprint: fingerprintForPin(hostKeyPin),
		TeamMirror:         mirror,
		Version:            nextVersion,
		UpdatedBy:          actor,
		UpdatedAt:          &nowMs,
	}
	if existing != nil && existing.URL == rawURL {
		updated.LastTest = existing.LastTest
		updated.DriftLines = append([]string(nil), existing.DriftLines...)
		updated.DriftReportedAt = existing.DriftReportedAt
	}

	if err := s.remoteStore.Save(ctx, updated); err != nil {
		return nil, err
	}

	auditDetails := map[string]any{
		"url":                  updated.URL,
		"host_kind":            updated.HostKind,
		"auth_kind":            string(updated.AuthKind),
		"secret_ref":           updated.SecretRef,
		"secret_set":           updated.SecretSet,
		"secret_changed":       secretChanged,
		"host_key_fingerprint": updated.HostKeyFingerprint,
		"team_mirror_enabled":  updated.TeamMirror.Enabled,
		"team_mirror_org":      updated.TeamMirror.Org,
		"team_mirror_team":     updated.TeamMirror.Team,
		"version":              updated.Version,
	}
	if err := s.recordAuditStandalone(ctx, AuditEvent{
		Actor:   actor,
		Action:  AuditDevinfoRemoteSaved,
		Target:  "devinfo_remote",
		Details: auditDetails,
	}); err != nil {
		return nil, err
	}
	_ = s.recordAuditStandalone(ctx, AuditEvent{
		Actor:  actor,
		Action: AuditSettingChanged,
		Target: "devinfo.remote",
		Details: map[string]any{
			"setting_key": "devinfo.remote",
			"old":         remoteAuditSummary(existing),
			"new":         remoteAuditSummary(&updated),
			"version":     updated.Version,
		},
	})

	s.appendHubRemoteEventBestEffort(ctx, EventDevinfoRemoteSaved, &updated)
	return &updated, nil
}

// TestDevinfoRemote executes the ordered R40 Git connectivity checks against the saved remote
// or a draft configuration, stopping at the first failure and marking subsequent checks skipped
// (WP-192, matching archive/remote's exact 6-check semantics):
//  1. `dns`: hostname resolution
//  2. `tcp_tls` (HTTPS) OR `ssh_host_key` (SSH, verifying/pinning server host key)
//  3. `auth`: credential probe
//  4. `read`: `git ls-remote`
//  5. `write`: push `refs/guildhall/connectivity-test/<ts>` and immediately delete it
func (s *Service) TestDevinfoRemote(ctx context.Context, in TestDevinfoRemoteInput) (TestResult, error) {
	if in.Draft != nil {
		defer in.Draft.Token.Zero()
	}
	if isMobileOrH5Client(in.ClientKind) {
		return TestResult{}, newError(ErrDesktopRequired, "testing the devinfo remote requires a desktop client", nil)
	}
	if err := s.authorizeView(ctx, in.ActorID); err != nil {
		return TestResult{}, err
	}
	actor := strings.TrimSpace(in.ActorID)
	if actor == "" {
		actor = "system"
	}

	if !s.remoteTestRunning.CompareAndSwap(false, true) {
		return TestResult{}, newError(ErrTestRunning, "a devinfo remote connectivity test is already running", nil)
	}
	defer s.remoteTestRunning.Store(false)

	var (
		rawURL     string
		authKind   GitAuthKind
		hostKeyPin string
		secret     secrets.Secret
		saved      *DevinfoRemote
		err        error
	)
	if in.UseSaved || in.Draft == nil {
		saved, err = s.loadRemote(ctx)
		if err != nil {
			return TestResult{}, err
		}
		if saved == nil || strings.TrimSpace(saved.URL) == "" {
			return TestResult{}, newError(ErrNotFound, "devinfo remote is not configured", nil)
		}
		rawURL = saved.URL
		authKind = saved.AuthKind
		hostKeyPin = saved.HostKeyPin
		if saved.SecretRef != "" {
			if s.secrets == nil {
				return TestResult{}, newError(ErrInvalidArgument, "secrets store is not configured", nil)
			}
			secret, err = s.secrets.Get(ctx, saved.SecretRef)
			if err != nil {
				return TestResult{}, fmt.Errorf("devaccounts: load devinfo secret: %w", err)
			}
			defer secret.Zero()
		}
	} else {
		rawURL = strings.TrimSpace(in.Draft.URL)
		authKind = in.Draft.AuthKind
		switch authKind {
		case AuthHTTPSToken:
			if !in.Draft.Token.IsEmpty() {
				raw := in.Draft.Token.Bytes()
				secret = secrets.NewSecretBytes(raw)
				secrets.ZeroBytes(raw)
				defer secret.Zero()
			} else if cur, lerr := s.loadRemote(ctx); lerr == nil && cur != nil && cur.AuthKind == AuthHTTPSToken && cur.SecretRef != "" && s.secrets != nil {
				if sec, serr := s.secrets.Get(ctx, cur.SecretRef); serr == nil {
					secret = sec
					defer secret.Zero()
				}
			}
		case AuthSSHDeployKey:
			if cur, lerr := s.loadRemote(ctx); lerr == nil && cur != nil && cur.AuthKind == AuthSSHDeployKey {
				hostKeyPin = cur.HostKeyPin
				if cur.SecretRef != "" && s.secrets != nil {
					if sec, serr := s.secrets.Get(ctx, cur.SecretRef); serr == nil {
						secret = sec
						defer secret.Zero()
					}
				}
			}
		}
	}

	startedAt := s.now().UTC().UnixMilli()
	testID := "tst_" + ulid.Make().String()

	parsed, parseErr := parseDevinfoGitURL(rawURL)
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
		for i := range res.Checks {
			res.Checks[i].ErrorText = secrets.ScrubString(res.Checks[i].ErrorText, secret)
		}

		pinnedNow := false
		if saved != nil {
			cp := cloneDevinfoRemote(saved)
			trCopy := res
			cp.LastTest = &trCopy
			if passed && transportKey == CheckHostKey && strings.TrimSpace(cp.HostKeyPin) == "" && observedHostKey != nil {
				cp.HostKeyPin = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(observedHostKey)))
				cp.HostKeyFingerprint = ssh.FingerprintSHA256(observedHostKey)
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
			_ = s.remoteStore.Save(ctx, *cp)
		}

		checkSummaries := make([]map[string]any, 0, len(res.Checks))
		for _, c := range res.Checks {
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
			checkSummaries = append(checkSummaries, entry)
		}
		_ = s.recordAuditStandalone(ctx, AuditEvent{
			Actor:  actor,
			Action: AuditDevinfoRemoteTested,
			Target: "devinfo_remote",
			Details: map[string]any{
				"test_id":         res.TestID,
				"url":             rawURL,
				"auth_kind":       string(authKind),
				"ok":              passed,
				"host_key_pinned": pinnedNow,
				"summary":         res.Summary,
				"checks":          checkSummaries,
			},
		})
		s.appendHubRemoteTestedEventBestEffort(ctx, &res)
		return res
	}

	appendSkipped := func(keys ...string) {
		for _, k := range keys {
			res.Checks = append(res.Checks, TestCheck{
				Key:   k,
				State: CheckSkipped,
			})
		}
	}

	if parseErr != nil {
		res.Checks = append(res.Checks, TestCheck{
			Key:       CheckDNS,
			State:     CheckFail,
			ErrorText: parseErr.Error(),
		})
		appendSkipped(transportKey, CheckAuth, CheckRead, CheckWrite)
		return finish(false, parseErr.Error(), nil), nil
	}

	// Step 1: DNS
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
				Facts:      map[string]string{"host": parsed.Host},
			})
			appendSkipped(transportKey, CheckAuth, CheckRead, CheckWrite)
			return finish(false, "DNS lookup failed: "+errText, nil), nil
		}
	}
	res.Checks = append(res.Checks, TestCheck{
		Key:        CheckDNS,
		State:      CheckPass,
		DurationMs: time.Since(t0).Milliseconds(),
		Facts:      map[string]string{"host": parsed.Host},
	})

	// Step 2: TCP/TLS or SSH host key
	t1 := time.Now()
	var observedHostKey ssh.PublicKey
	if transportKey == CheckHostKey {
		if !parsed.IsLocal {
			pubKey, herr := s.probeSSHHostKey(ctx, parsed, hostKeyPin)
			if herr != nil {
				facts := map[string]string{}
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
		facts := map[string]string{}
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
					Facts:      map[string]string{"scheme": parsed.Scheme},
				})
				appendSkipped(CheckAuth, CheckRead, CheckWrite)
				return finish(false, "TCP/TLS check failed: "+terr.Error(), nil), nil
			}
		}
		res.Checks = append(res.Checks, TestCheck{
			Key:        CheckTLS,
			State:      CheckPass,
			DurationMs: time.Since(t1).Milliseconds(),
			Facts:      map[string]string{"scheme": parsed.Scheme},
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
				Facts:      map[string]string{"auth_kind": string(authKind)},
			})
			appendSkipped(CheckRead, CheckWrite)
			return finish(false, "Authentication failed: "+errText, nil), nil
		}
	}
	res.Checks = append(res.Checks, TestCheck{
		Key:        CheckAuth,
		State:      CheckPass,
		DurationMs: time.Since(t2).Milliseconds(),
		Facts:      map[string]string{"auth_kind": string(authKind)},
	})

	// Ephemeral Git auth env for Steps 4 (read) and 5 (write).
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
		})
		appendSkipped(CheckWrite)
		return finish(false, "Prepare git auth failed: "+errText, nil), nil
	}
	defer ae.cleanup()

	// Step 4: Read (git ls-remote)
	t3 := time.Now()
	lsOut, rerr := s.runGit(ctx, "", ae, secret, "ls-remote", rawURL)
	if rerr != nil {
		errText := secrets.ScrubString(rerr.Error(), secret)
		res.Checks = append(res.Checks, TestCheck{
			Key:        CheckRead,
			State:      CheckFail,
			ErrorText:  errText,
			DurationMs: time.Since(t3).Milliseconds(),
		})
		appendSkipped(CheckWrite)
		return finish(false, "Read check (git ls-remote) failed: "+errText, nil), nil
	}
	matchCount := 0
	for _, line := range strings.Split(lsOut, "\n") {
		if strings.Contains(line, "\trefs/heads/match/") {
			matchCount++
		}
	}
	res.Checks = append(res.Checks, TestCheck{
		Key:        CheckRead,
		State:      CheckPass,
		DurationMs: time.Since(t3).Milliseconds(),
		Facts: map[string]string{
			"match_branches": fmt.Sprintf("%d", matchCount),
		},
	})

	// Step 5: Write (push refs/guildhall/connectivity-test/<ts> and immediately delete it)
	t4 := time.Now()
	if werr := s.runWriteProbe(ctx, rawURL, ae, secret); werr != nil {
		errText := secrets.ScrubString(werr.Error(), secret)
		res.Checks = append(res.Checks, TestCheck{
			Key:        CheckWrite,
			State:      CheckFail,
			ErrorText:  errText,
			DurationMs: time.Since(t4).Milliseconds(),
		})
		return finish(false, "Write test failed: "+errText, nil), nil
	}
	res.Checks = append(res.Checks, TestCheck{
		Key:        CheckWrite,
		State:      CheckPass,
		DurationMs: time.Since(t4).Milliseconds(),
		Facts:      map[string]string{"probe_ref_deleted": "true"},
	})

	return finish(true, "All devinfo remote connectivity checks passed", observedHostKey), nil
}

// ---------- GitHub Team Mirror Drift Detection (read-only, NEVER modifies GitHub team) ----------

// CheckTeamMirrorDrift compares Guild Hall active `release_manager` holders against the mirrored
// GitHub team via the read-only GitHubTeamReader port. If drift exists, it raises ONE `info` alert
// via AlertRaiser (`devinfo.mirror.drift`), persists the drift line on DevinfoRemote, writes audit
// `devinfo.drift_reported`, emits `devinfo.drift_reported`, and NEVER mutates the GitHub team (WP-192).
func (s *Service) CheckTeamMirrorDrift(ctx context.Context) (DriftReport, error) {
	nowMs := s.now().UTC().UnixMilli()
	rem, err := s.loadRemote(ctx)
	if err != nil {
		return DriftReport{}, err
	}
	if rem == nil || !rem.TeamMirror.Enabled || strings.TrimSpace(rem.TeamMirror.Org) == "" || strings.TrimSpace(rem.TeamMirror.Team) == "" {
		return DriftReport{
			Enabled:    false,
			ReportedAt: nowMs,
		}, nil
	}
	if s.ghTeams == nil {
		return DriftReport{}, newError(ErrInvalidArgument, "GitHub team reader is not configured", nil)
	}
	if s.releaseManagers == nil {
		return DriftReport{}, newError(ErrInvalidArgument, "release manager lister is not configured", nil)
	}

	org := strings.TrimSpace(rem.TeamMirror.Org)
	team := strings.TrimSpace(rem.TeamMirror.Team)
	teamLabel := org + "/" + team

	ghLogins, err := s.ghTeams.ListTeamMembers(ctx, org, team)
	if err != nil {
		return DriftReport{}, fmt.Errorf("devaccounts: read GitHub team %s: %w", teamLabel, err)
	}
	rms, err := s.releaseManagers.ListReleaseManagers(ctx)
	if err != nil {
		return DriftReport{}, fmt.Errorf("devaccounts: list Guild Hall release managers: %w", err)
	}

	ghByLower := make(map[string]string, len(ghLogins))
	for _, l := range ghLogins {
		trimmed := strings.TrimSpace(l)
		if trimmed != "" {
			ghByLower[strings.ToLower(trimmed)] = trimmed
		}
	}

	rmByLower := make(map[string]ReleaseManagerMember, len(rms))
	var items []DriftItem
	for _, rm := range rms {
		login := strings.TrimSpace(rm.GitHubLogin)
		if login == "" {
			items = append(items, DriftItem{
				Kind:       "no_github_login",
				MemberID:   rm.MemberID,
				MemberName: rm.Name,
				Severity:   "info",
			})
			continue
		}
		low := strings.ToLower(login)
		rmByLower[low] = rm
		if _, inTeam := ghByLower[low]; !inTeam {
			items = append(items, DriftItem{
				Kind:        "missing_in_team",
				MemberID:    rm.MemberID,
				MemberName:  rm.Name,
				GitHubLogin: login,
				Severity:    "info",
			})
		}
	}

	ghSorted := make([]string, 0, len(ghByLower))
	for low := range ghByLower {
		ghSorted = append(ghSorted, low)
	}
	slices.Sort(ghSorted)
	for _, low := range ghSorted {
		if _, hasGrant := rmByLower[low]; !hasGrant {
			items = append(items, DriftItem{
				Kind:        "extra_in_team",
				GitHubLogin: ghByLower[low],
				Severity:    "info",
			})
		}
	}

	report := DriftReport{
		Enabled:    true,
		TeamLabel:  teamLabel,
		Items:      items,
		ReportedAt: nowMs,
	}

	dedupeKey := AlertKindDevinfoAccessDrift + ":" + teamLabel
	prevLines := append([]string(nil), rem.DriftLines...)

	updated := cloneDevinfoRemote(rem)
	updated.DriftReportedAt = &nowMs
	if len(items) == 0 {
		updated.DriftLines = nil
		if s.alerts != nil {
			if err := s.alerts.Clear(ctx, dedupeKey); err == nil {
				report.AlertCleared = true
			}
		}
	} else {
		diffSummary := formatDriftDiffSummary(items)
		msgEN := FormatMirrorDriftEN(teamLabel, diffSummary)
		msgZH := FormatMirrorDriftZH(teamLabel, diffSummary)
		report.DiffSummary = diffSummary
		report.MessageEN = msgEN
		report.MessageZH = msgZH
		updated.DriftLines = []string{msgEN}

		if s.alerts != nil {
			if err := s.alerts.Raise(ctx, Alert{
				Kind:       AlertKindDevinfoAccessDrift,
				Severity:   "info",
				Source:     "devaccounts",
				SubjectRef: teamLabel,
				TitleKey:   I18nMirrorDrift,
				DedupeKey:  dedupeKey,
				Detail: map[string]any{
					"team":       teamLabel,
					"diff":       diffSummary,
					"message_en": msgEN,
					"message_zh": msgZH,
					"items":      items,
				},
			}); err != nil {
				return DriftReport{}, fmt.Errorf("devaccounts: raise mirror drift alert: %w", err)
			}
			report.AlertRaised = true
		}
	}

	if err := s.remoteStore.Save(ctx, *updated); err != nil {
		return DriftReport{}, err
	}

	if len(items) > 0 || !slices.Equal(prevLines, updated.DriftLines) {
		_ = s.recordAuditStandalone(ctx, AuditEvent{
			Actor:  "system",
			Action: AuditDevinfoDriftReported,
			Target: teamLabel,
			Details: map[string]any{
				"team":        teamLabel,
				"diff":        report.DiffSummary,
				"drift_count": len(items),
				"items":       items,
			},
		})
		s.appendHubRemoteEventBestEffort(ctx, EventDevinfoDriftReported, updated)
	}

	return report, nil
}

func formatDriftDiffSummary(items []DriftItem) string {
	var extra, missing, noLogin []string
	for _, it := range items {
		switch it.Kind {
		case "extra_in_team":
			extra = append(extra, "@"+it.GitHubLogin)
		case "missing_in_team":
			missing = append(missing, "@"+it.GitHubLogin)
		case "no_github_login":
			label := it.MemberName
			if label == "" {
				label = it.MemberID
			}
			noLogin = append(noLogin, label)
		}
	}
	var parts []string
	if len(extra) > 0 {
		parts = append(parts, "extra in team: "+strings.Join(extra, ", "))
	}
	if len(missing) > 0 {
		parts = append(parts, "missing from team: "+strings.Join(missing, ", "))
	}
	if len(noLogin) > 0 {
		parts = append(parts, "no GitHub login linked: "+strings.Join(noLogin, ", "))
	}
	return strings.Join(parts, "; ")
}

// ---------- Low-level Git & SSH connectivity helpers (reusing archive/remote semantics) ----------

type parsedDevinfoURL struct {
	Raw     string
	Scheme  string
	User    string
	Host    string
	Port    string
	Path    string
	IsSSH   bool
	IsLocal bool
}

func parseDevinfoGitURL(raw string) (parsedDevinfoURL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return parsedDevinfoURL{}, newFieldError(ErrURLInvalid, "devinfo remote URL is required", FieldError{
			Field:   "url",
			Reason:  ReasonURLInvalid,
			Message: "devinfo remote URL is required",
		})
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return parsedDevinfoURL{}, newFieldError(ErrURLInvalid, "devinfo remote URL must not contain whitespace", FieldError{
			Field:   "url",
			Reason:  ReasonURLInvalid,
			Message: "URL must not contain whitespace",
		})
	}

	switch {
	case strings.HasPrefix(s, "https://"), strings.HasPrefix(s, "http://"), strings.HasPrefix(s, "ssh://"):
		u, err := url.Parse(s)
		if err != nil || u.Hostname() == "" {
			return parsedDevinfoURL{}, newFieldError(ErrURLInvalid, fmt.Sprintf("invalid Git URL %q", s), FieldError{
				Field:   "url",
				Reason:  ReasonURLInvalid,
				Message: "invalid Git URL",
			})
		}
		if u.User != nil {
			if _, hasPass := u.User.Password(); hasPass {
				return parsedDevinfoURL{}, newFieldError(ErrURLInvalid, "put credentials in the fields below, not in the URL", FieldError{
					Field:   "url",
					Reason:  ReasonURLInvalid,
					Message: "credentials must not be embedded in the URL",
				})
			}
			if u.Scheme != "ssh" && u.User.Username() != "" {
				return parsedDevinfoURL{}, newFieldError(ErrURLInvalid, "put credentials in the fields below, not in the URL", FieldError{
					Field:   "url",
					Reason:  ReasonURLInvalid,
					Message: "credentials must not be embedded in the URL",
				})
			}
		}
		if strings.Trim(u.Path, "/") == "" {
			return parsedDevinfoURL{}, newFieldError(ErrURLInvalid, "devinfo remote URL must include a repository path", FieldError{
				Field:   "url",
				Reason:  ReasonURLInvalid,
				Message: "repository path is required",
			})
		}
		port := u.Port()
		if port == "" {
			switch u.Scheme {
			case "https":
				port = "443"
			case "http":
				port = "80"
			case "ssh":
				port = "22"
			}
		}
		user := ""
		if u.User != nil {
			user = u.User.Username()
		}
		if u.Scheme == "ssh" && user == "" {
			user = "git"
		}
		return parsedDevinfoURL{
			Raw:    s,
			Scheme: u.Scheme,
			User:   user,
			Host:   u.Hostname(),
			Port:   port,
			Path:   u.Path,
			IsSSH:  u.Scheme == "ssh",
		}, nil

	case strings.HasPrefix(s, "file://"):
		u, err := url.Parse(s)
		if err != nil || u.Path == "" {
			return parsedDevinfoURL{}, newFieldError(ErrURLInvalid, fmt.Sprintf("invalid file URL %q", s), FieldError{
				Field:   "url",
				Reason:  ReasonURLInvalid,
				Message: "invalid file URL",
			})
		}
		return parsedDevinfoURL{
			Raw:     s,
			Scheme:  "file",
			Path:    u.Path,
			IsLocal: true,
		}, nil

	case strings.Contains(s, ":") && !strings.Contains(s, "://") && !filepath.IsAbs(s):
		hostPart, repoPath, ok := strings.Cut(s, ":")
		if !ok || strings.TrimSpace(hostPart) == "" || strings.TrimSpace(repoPath) == "" {
			return parsedDevinfoURL{}, newFieldError(ErrURLInvalid, fmt.Sprintf("invalid SSH Git URL %q", s), FieldError{
				Field:   "url",
				Reason:  ReasonURLInvalid,
				Message: "invalid SSH Git URL",
			})
		}
		user := "git"
		host := hostPart
		if u, h, hasAt := strings.Cut(hostPart, "@"); hasAt {
			if strings.Contains(u, ":") {
				return parsedDevinfoURL{}, newFieldError(ErrURLInvalid, "put credentials in the fields below, not in the URL", FieldError{
					Field:   "url",
					Reason:  ReasonURLInvalid,
					Message: "credentials must not be embedded in the URL",
				})
			}
			if strings.TrimSpace(u) == "" || strings.TrimSpace(h) == "" {
				return parsedDevinfoURL{}, newFieldError(ErrURLInvalid, fmt.Sprintf("invalid SSH Git URL %q", s), FieldError{
					Field:   "url",
					Reason:  ReasonURLInvalid,
					Message: "invalid SSH Git URL",
				})
			}
			user = u
			host = h
		}
		return parsedDevinfoURL{
			Raw:    s,
			Scheme: "ssh",
			User:   user,
			Host:   host,
			Port:   "22",
			Path:   repoPath,
			IsSSH:  true,
		}, nil

	default:
		return parsedDevinfoURL{}, newFieldError(ErrURLInvalid, fmt.Sprintf("devinfo remote URL %q must use https://, ssh://, or git@host:path", s), FieldError{
			Field:   "url",
			Reason:  ReasonURLInvalid,
			Message: "unsupported Git remote URL scheme",
		})
	}
}

func inferHostKind(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	switch {
	case strings.Contains(h, "github"):
		return "github"
	case strings.Contains(h, "gitlab"):
		return "gitlab"
	case strings.Contains(h, "gitea") || strings.Contains(h, "forgejo"):
		return "gitea"
	default:
		return "generic"
	}
}

func (s *Service) probeTCPTLS(ctx context.Context, parsed parsedDevinfoURL) error {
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

func (s *Service) probeSSHHostKey(ctx context.Context, parsed parsedDevinfoURL, hostKeyPin string) (ssh.PublicKey, error) {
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
	parsed parsedDevinfoURL,
	authKind GitAuthKind,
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
		req.Header.Set("User-Agent", "git/guildhall-devinfo")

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
		default:
			return nil
		}

	default:
		return fmt.Errorf("unsupported auth_kind %q", authKind)
	}
}

func (s *Service) runWriteProbe(ctx context.Context, repoURL string, ae *gitAuthEnv, secret secrets.Secret) error {
	scratch, cleanupScratch, err := s.makeScratchDir("devinfotest")
	if err != nil {
		return err
	}
	defer cleanupScratch()

	testRef := fmt.Sprintf("refs/guildhall/connectivity-test/%d", s.now().UTC().UnixMilli())
	if _, err := s.runGit(ctx, scratch, ae, secret, "init", "-q"); err != nil {
		return fmt.Errorf("git init scratch: %w", err)
	}
	if _, err := s.runGit(ctx, scratch, ae, secret, "commit", "--allow-empty", "-m", "guildhall devinfo connectivity test"); err != nil {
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

func (s *Service) prepareGitAuth(authKind GitAuthKind, secret secrets.Secret, knownHostsLine string) (*gitAuthEnv, error) {
	ae := &gitAuthEnv{
		env: append(os.Environ(),
			"GIT_TERMINAL_PROMPT=0",
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=credential.helper",
			"GIT_CONFIG_VALUE_0=",
			"GIT_AUTHOR_NAME=Guild Hall Devinfo",
			"GIT_AUTHOR_EMAIL=devinfo@guildhall.local",
			"GIT_COMMITTER_NAME=Guild Hall Devinfo",
			"GIT_COMMITTER_EMAIL=devinfo@guildhall.local",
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
		keyFile, err := os.CreateTemp("", ".gh-devinfo-key-*")
		if err != nil {
			return nil, fmt.Errorf("devaccounts: create ssh key temp file: %w", err)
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
			khFile, err := os.CreateTemp("", ".gh-devinfo-known-hosts-*")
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
		askFile, err := os.CreateTemp("", ".gh-devinfo-askpass-*")
		if err != nil {
			return nil, fmt.Errorf("devaccounts: create askpass script: %w", err)
		}
		askPath := askFile.Name()
		ae.tempFiles = append(ae.tempFiles, askPath)
		script := "#!/bin/sh\ncase \"$1\" in\n*Username*) printf '%s\\n' 'x-access-token' ;;\n*) printf '%s\\n' \"$GUILDHALL_DEVINFO_TOKEN\" ;;\nesac\n"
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
			"GUILDHALL_DEVINFO_TOKEN="+secret.Value(),
		)
	}
	return ae, nil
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
			return "", fmt.Errorf("git %s: %s", firstArg(args), scrubbed)
		}
		return "", fmt.Errorf("git %s: %w", firstArg(args), err)
	}
	return scrubbed, nil
}

func (s *Service) makeScratchDir(prefix string) (string, func(), error) {
	base := s.scratchBaseDir
	if base != "" {
		if err := os.MkdirAll(base, 0o700); err != nil {
			return "", nil, fmt.Errorf("devaccounts: mkdir scratch base %s: %w", base, err)
		}
	}
	dir, err := os.MkdirTemp(base, "scratch-"+prefix+"-")
	if err != nil {
		return "", nil, fmt.Errorf("devaccounts: create scratch dir: %w", err)
	}
	cleanupFn := func() {
		if s.deleter != nil {
			if err := s.deleter.Delete(context.Background(), dir); err == nil {
				return
			}
		}
		_ = removeTreeBottomUp(dir)
	}
	return dir, cleanupFn, nil
}

// removeTreeBottomUp deletes files and empty subdirectories using os.Remove only (never os.RemoveAll).
func removeTreeBottomUp(root string) error {
	var paths []string
	_ = filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
		if err == nil {
			paths = append(paths, p)
		}
		return nil
	})
	for i := len(paths) - 1; i >= 0; i-- {
		_ = os.Remove(paths[i])
	}
	return nil
}

func generateEd25519DeployKey() (priv secrets.Secret, pubAuthorized string, err error) {
	pubKey, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return secrets.Secret{}, "", fmt.Errorf("devaccounts: generate ed25519 key: %w", err)
	}
	defer func() {
		for i := range privKey {
			privKey[i] = 0
		}
	}()

	sshPub, err := ssh.NewPublicKey(pubKey)
	if err != nil {
		return secrets.Secret{}, "", fmt.Errorf("devaccounts: convert ssh public key: %w", err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(privKey, "guildhall-devinfo-deploy-key")
	if err != nil {
		return secrets.Secret{}, "", fmt.Errorf("devaccounts: marshal ssh private key: %w", err)
	}
	defer func() {
		for i := range pemBlock.Bytes {
			pemBlock.Bytes[i] = 0
		}
	}()

	var buf bytes.Buffer
	if err := pem.Encode(&buf, pemBlock); err != nil {
		return secrets.Secret{}, "", fmt.Errorf("devaccounts: encode ssh private key pem: %w", err)
	}
	rawPEM := buf.Bytes()
	sec := secrets.NewSecretBytes(rawPEM)
	for i := range rawPEM {
		rawPEM[i] = 0
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " guildhall-devinfo"
	return sec, pubLine, nil
}

func fingerprintForPin(pin string) string {
	p := strings.TrimSpace(pin)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "SHA256:") {
		return p
	}
	if pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(p)); err == nil {
		return ssh.FingerprintSHA256(pub)
	}
	return p
}

func hostKeyMatchesPin(presented ssh.PublicKey, pin string) bool {
	p := strings.TrimSpace(pin)
	if p == "" {
		return false
	}
	if strings.HasPrefix(p, "SHA256:") {
		return ssh.FingerprintSHA256(presented) == p
	}
	pinnedKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(p))
	if err != nil {
		return false
	}
	return bytes.Equal(pinnedKey.Marshal(), presented.Marshal())
}

func formatKnownHostsLine(host, port string, pubKey ssh.PublicKey) string {
	hostToken := host
	if port != "" && port != "22" {
		hostToken = fmt.Sprintf("[%s]:%s", host, port)
	}
	return fmt.Sprintf("%s %s\n", hostToken, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pubKey))))
}

func formatKnownHostsFromPin(host, port, pin string) (string, bool) {
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(pin)))
	if err != nil {
		return "", false
	}
	return formatKnownHostsLine(host, port, pub), true
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func firstArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

func (s *Service) loadRemote(ctx context.Context) (*DevinfoRemote, error) {
	if s.remoteStore == nil {
		return nil, nil
	}
	return s.remoteStore.Load(ctx)
}

func remoteAuditSummary(r *DevinfoRemote) map[string]any {
	if r == nil {
		return map[string]any{"configured": false}
	}
	return map[string]any{
		"configured":           true,
		"url":                  r.URL,
		"host_kind":            r.HostKind,
		"auth_kind":            string(r.AuthKind),
		"secret_ref":           r.SecretRef,
		"secret_set":           r.SecretSet,
		"host_key_fingerprint": r.HostKeyFingerprint,
		"team_mirror_enabled":  r.TeamMirror.Enabled,
		"team_mirror_org":      r.TeamMirror.Org,
		"team_mirror_team":     r.TeamMirror.Team,
		"version":              r.Version,
	}
}

func (s *Service) appendHubRemoteEventBestEffort(ctx context.Context, eventType string, rem *DevinfoRemote) {
	if s.store == nil || rem == nil {
		return
	}
	raw, err := protojson.Marshal(&v1.DevinfoRemotePayload{
		Remote: DevinfoRemoteToProto(rem),
	})
	if err != nil {
		s.logger.Warn("devaccounts: marshal remote hub event failed", "event", eventType, "err", err)
		return
	}
	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, aerr := w.AppendEvent(ctx, "hub", eventType, raw)
		return aerr
	}); err != nil {
		s.logger.Warn("devaccounts: append remote hub event failed", "event", eventType, "err", err)
	}
}

func (s *Service) appendHubRemoteTestedEventBestEffort(ctx context.Context, tr *TestResult) {
	if s.store == nil || tr == nil {
		return
	}
	raw, err := protojson.Marshal(&v1.TestPayload{
		TestId:    tr.TestID,
		Kind:      "devinfo_remote",
		SubjectId: "devinfo_remote",
		Result:    TestResultToProto(tr),
	})
	if err != nil {
		s.logger.Warn("devaccounts: marshal remote_tested hub event failed", "err", err)
		return
	}
	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, aerr := w.AppendEvent(ctx, "hub", EventDevinfoRemoteTested, raw)
		return aerr
	}); err != nil {
		s.logger.Warn("devaccounts: append remote_tested hub event failed", "err", err)
	}
}
