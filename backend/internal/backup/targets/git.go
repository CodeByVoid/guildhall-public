package targets

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GitOptions configures GitDriver.
type GitOptions struct {
	// GitBin overrides the git executable path (defaults to "git").
	GitBin string
	// ScratchBaseDir is the parent folder for short-lived git scratch checkouts
	// (e.g. $GH/backups/drills). When unset, os.TempDir() is used.
	ScratchBaseDir string
	// RemoveDir deletes a scratch directory tree (wired to cleanup.Deleter.Delete in production).
	// When nil, removeTreeSafe removes files and empty directories via os.Remove (never os.RemoveAll).
	RemoveDir DirRemover
	// ChunkBytes overrides the 50 MiB file split threshold (Master Plan C22).
	ChunkBytes int64
	LookupHost LookupHostFunc
	Dial       DialFunc
	Now        func() time.Time
}

// GitDriver stores small encrypted backup sets on orphan Git branches
// `backups/<hub_id>/<group>` with 50 MiB file splitting and a 200 MiB set cap
// (Master Plan C22, Dev Plan §3.4, R41).
type GitDriver struct {
	gitBin      string
	scratchBase string
	removeDir   DirRemover
	chunkBytes  int64
	lookupHost  LookupHostFunc
	dial        DialFunc
	now         func() time.Time
}

// NewGitDriver creates a GitDriver.
func NewGitDriver(opts GitOptions) *GitDriver {
	bin := strings.TrimSpace(opts.GitBin)
	if bin == "" {
		bin = "git"
	}
	chunk := opts.ChunkBytes
	if chunk <= 0 {
		chunk = DefaultGitChunkBytes
	}
	lookup := opts.LookupHost
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}
	dial := opts.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &GitDriver{
		gitBin:      bin,
		scratchBase: strings.TrimSpace(opts.ScratchBaseDir),
		removeDir:   opts.RemoveDir,
		chunkBytes:  chunk,
		lookupHost:  lookup,
		dial:        dial,
		now:         nowFn,
	}
}

// Kind returns KindGit.
func (*GitDriver) Kind() Kind { return KindGit }

// gitAuthEnv materializes temporary mode-0600/0700 auth helpers for a single git invocation and
// cleans them up via single-file os.Remove on close. Secrets never appear in URLs, argv, or logs.
type gitAuthEnv struct {
	env       []string
	tempFiles []string
}

func (a *gitAuthEnv) cleanup() {
	for _, p := range a.tempFiles {
		_ = os.Remove(p)
	}
}

func (d *GitDriver) prepareGitAuth(cfg GitConfig, creds Credentials) (*gitAuthEnv, error) {
	ae := &gitAuthEnv{
		env: append(os.Environ(),
			"GIT_TERMINAL_PROMPT=0",
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=credential.helper",
			"GIT_CONFIG_VALUE_0=",
			"GIT_AUTHOR_NAME=Guild Hall Backup",
			"GIT_AUTHOR_EMAIL=backup@guildhall.local",
			"GIT_COMMITTER_NAME=Guild Hall Backup",
			"GIT_COMMITTER_EMAIL=backup@guildhall.local",
		),
	}
	if creds.Value.IsEmpty() {
		return ae, nil
	}
	switch cfg.AuthKind {
	case GitAuthSSHDeployKey:
		keyFile, err := os.CreateTemp("", ".gh-git-key-*")
		if err != nil {
			return nil, fmt.Errorf("targets: create ssh key temp file: %w", err)
		}
		keyPath := keyFile.Name()
		ae.tempFiles = append(ae.tempFiles, keyPath)
		if err := keyFile.Chmod(0o600); err != nil {
			_ = keyFile.Close()
			ae.cleanup()
			return nil, err
		}
		raw := creds.Value.Bytes()
		_, werr := keyFile.Write(raw)
		for i := range raw {
			raw[i] = 0
		}
		cerr := keyFile.Close()
		if werr != nil || cerr != nil {
			ae.cleanup()
			return nil, errors.Join(werr, cerr)
		}
		sshCmd := fmt.Sprintf("ssh -i %s -o IdentitiesOnly=yes -o BatchMode=yes", shellQuote(keyPath))
		if pin := strings.TrimSpace(cfg.HostKeyPin); pin != "" {
			khFile, err := os.CreateTemp("", ".gh-known-hosts-*")
			if err != nil {
				ae.cleanup()
				return nil, err
			}
			khPath := khFile.Name()
			ae.tempFiles = append(ae.tempFiles, khPath)
			_, werr := khFile.WriteString(pin + "\n")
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
	case GitAuthHTTPSToken:
		// Use a tiny ephemeral GIT_ASKPASS script + env var so the token never hits URLs or logs.
		askFile, err := os.CreateTemp("", ".gh-askpass-*")
		if err != nil {
			return nil, fmt.Errorf("targets: create askpass script: %w", err)
		}
		askPath := askFile.Name()
		ae.tempFiles = append(ae.tempFiles, askPath)
		script := "#!/bin/sh\ncase \"$1\" in\n*Username*) printf '%s\\n' 'x-access-token' ;;\n*) printf '%s\\n' \"$GUILDHALL_GIT_TOKEN\" ;;\nesac\n"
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
			"GUILDHALL_GIT_TOKEN="+creds.Value.Value(),
		)
	}
	return ae, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func (d *GitDriver) runGit(ctx context.Context, dir string, ae *gitAuthEnv, creds Credentials, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, d.gitBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if ae != nil {
		cmd.Env = ae.env
	}
	out, err := cmd.CombinedOutput()
	scrubbed := creds.Scrub(strings.TrimSpace(string(out)))
	if err != nil {
		lower := strings.ToLower(scrubbed)
		if strings.Contains(lower, "authentication failed") ||
			strings.Contains(lower, "permission denied") ||
			strings.Contains(lower, "could not read username") ||
			strings.Contains(lower, "invalid username or password") ||
			strings.Contains(lower, "403") || strings.Contains(lower, "401") {
			return scrubbed, fmt.Errorf("%w: git %s: %s", ErrAuthFailed, args[0], scrubbed)
		}
		return scrubbed, fmt.Errorf("%w: git %s: %s (%v)", ErrUnreachable, args[0], scrubbed, err)
	}
	return scrubbed, nil
}

func (d *GitDriver) makeScratchDir() (string, func(), error) {
	base := d.scratchBase
	if base != "" {
		if err := os.MkdirAll(base, 0o700); err != nil {
			return "", nil, fmt.Errorf("targets: mkdir scratch base %s: %w", base, err)
		}
	}
	dir, err := os.MkdirTemp(base, "scratch-git-*")
	if err != nil {
		return "", nil, fmt.Errorf("targets: create git scratch dir: %w", err)
	}
	cleanup := func() {
		if d.removeDir != nil {
			if err := d.removeDir(context.Background(), dir); err == nil {
				return
			}
		}
		_ = removeTreeSafe(dir)
	}
	return dir, cleanup, nil
}

// removeTreeSafe deletes files and empty subdirectories bottom-up using only os.Remove (never os.RemoveAll).
func removeTreeSafe(root string) error {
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

// branchAndRelPath maps a logical object key onto an orphan Git branch per Master Plan C22:
// - sets/<tier>/<set_id>/<file>   -> branch backups/<hub_id>/sets/<tier>/<set_id>, file <file>
// - guildhall-test/<id>/<file>    -> branch backups/<hub_id>/test/<id>, file <file>
// - audit/<path>                  -> branch backups/<hub_id>/audit, file <path>
// - <other>                       -> branch backups/<hub_id>/root, file <other>
func gitBranchAndFile(hubID, key string) (branch string, relFile string, err error) {
	ck, err := cleanObjectKey(key)
	if err != nil {
		return "", "", err
	}
	id := strings.TrimSpace(hubID)
	if id == "" {
		id = "default"
	}
	segs := strings.Split(ck, "/")
	switch {
	case len(segs) >= 4 && segs[0] == "sets":
		branch = fmt.Sprintf("backups/%s/sets/%s/%s", id, segs[1], segs[2])
		relFile = strings.Join(segs[3:], "/")
	case len(segs) >= 3 && segs[0] == "guildhall-test":
		branch = fmt.Sprintf("backups/%s/test/%s", id, segs[1])
		relFile = strings.Join(segs[2:], "/")
	case len(segs) >= 2 && segs[0] == "audit":
		branch = fmt.Sprintf("backups/%s/audit", id)
		relFile = strings.Join(segs[1:], "/")
	default:
		branch = fmt.Sprintf("backups/%s/root", id)
		relFile = ck
	}
	return branch, relFile, nil
}

func gitKeyFromBranchAndFile(hubID, branch, relFile string) (string, bool) {
	id := strings.TrimSpace(hubID)
	if id == "" {
		id = "default"
	}
	prefix := "backups/" + id + "/"
	if !strings.HasPrefix(branch, prefix) {
		return "", false
	}
	rest := strings.TrimPrefix(branch, prefix)
	switch {
	case strings.HasPrefix(rest, "sets/"):
		return rest + "/" + relFile, true
	case strings.HasPrefix(rest, "test/"):
		return "guildhall-test/" + strings.TrimPrefix(rest, "test/") + "/" + relFile, true
	case rest == "audit":
		return "audit/" + relFile, true
	case rest == "root":
		return relFile, true
	default:
		return "", false
	}
}

type gitChunkManifest struct {
	TotalSize int64    `json:"total_size"`
	Parts     []string `json:"parts"`
}

func parseGitHostPort(raw string) (scheme, host, port string, isLocal bool) {
	if filepath.IsAbs(raw) || strings.HasPrefix(raw, "file://") {
		return "file", "", "", true
	}
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "ssh://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", "", "", false
		}
		p := u.Port()
		if p == "" {
			switch u.Scheme {
			case "https":
				p = "443"
			case "http":
				p = "80"
			case "ssh":
				p = "22"
			}
		}
		return u.Scheme, u.Hostname(), p, false
	}
	// scp-style git@host:org/repo.git
	hostPart, _, ok := strings.Cut(raw, ":")
	if !ok {
		return "", "", "", false
	}
	if _, h, hasUser := strings.Cut(hostPart, "@"); hasUser {
		hostPart = h
	}
	return "ssh", hostPart, "22", false
}

// TestConnection runs the Master Plan C22 / R40 checks in order:
// 1. dns
// 2. tcp_tls (or ssh_host_key)
// 3. auth + read (`git ls-remote`)
// 4. write (push `refs/guildhall/connectivity-test/<ts>` then delete it)
func (d *GitDriver) TestConnection(ctx context.Context, spec TargetSpec, creds Credentials, _ ProbeOptions) TestResult {
	res := TestResult{CheckedAt: d.now().UTC().UnixMilli()}
	if err := ParseConfig(&spec); err != nil {
		res.Checks = []CheckResult{{Check: "dns", Status: CheckFail, Message: err.Error()}}
		res.Summary = err.Error()
		return res
	}
	cfg := *spec.Git
	scheme, host, port, isLocal := parseGitHostPort(cfg.URL)

	// 1. DNS
	t0 := time.Now()
	if !isLocal && host != "" && net.ParseIP(host) == nil {
		if _, err := d.lookupHost(ctx, host); err != nil {
			msg := creds.Scrub(err.Error())
			res.Checks = []CheckResult{
				{Check: "dns", Status: CheckFail, DurationMs: time.Since(t0).Milliseconds(), Message: "DNS lookup failed", Detail: msg},
				{Check: "tcp_tls", Status: CheckSkipped},
				{Check: "auth", Status: CheckSkipped},
				{Check: "read", Status: CheckSkipped},
				{Check: "write", Status: CheckSkipped},
			}
			res.Summary = msg
			return res
		}
	}
	res.Checks = append(res.Checks, CheckResult{
		Check:      "dns",
		Status:     CheckPass,
		DurationMs: time.Since(t0).Milliseconds(),
		Message:    "host resolved",
	})

	// 2. TCP / TLS
	t1 := time.Now()
	if !isLocal && host != "" {
		addr := net.JoinHostPort(host, port)
		conn, err := d.dial(ctx, "tcp", addr)
		if err != nil {
			msg := creds.Scrub(err.Error())
			res.Checks = append(res.Checks,
				CheckResult{Check: "tcp_tls", Status: CheckFail, DurationMs: time.Since(t1).Milliseconds(), Message: "TCP connection failed", Detail: msg},
				CheckResult{Check: "auth", Status: CheckSkipped},
				CheckResult{Check: "read", Status: CheckSkipped},
				CheckResult{Check: "write", Status: CheckSkipped},
			)
			res.Summary = msg
			return res
		}
		if scheme == "https" {
			tconn := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
			if herr := tconn.HandshakeContext(ctx); herr != nil {
				_ = tconn.Close()
				msg := creds.Scrub(herr.Error())
				res.Checks = append(res.Checks,
					CheckResult{Check: "tcp_tls", Status: CheckFail, DurationMs: time.Since(t1).Milliseconds(), Message: "TLS handshake failed", Detail: msg},
					CheckResult{Check: "auth", Status: CheckSkipped},
					CheckResult{Check: "read", Status: CheckSkipped},
					CheckResult{Check: "write", Status: CheckSkipped},
				)
				res.Summary = msg
				return res
			}
			_ = tconn.Close()
		} else {
			_ = conn.Close()
		}
	}
	res.Checks = append(res.Checks, CheckResult{
		Check:      "tcp_tls",
		Status:     CheckPass,
		DurationMs: time.Since(t1).Milliseconds(),
		Message:    "transport reachable",
	})

	ae, err := d.prepareGitAuth(cfg, creds)
	if err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks,
			CheckResult{Check: "auth", Status: CheckFail, Message: "prepare credentials failed", Detail: msg},
			CheckResult{Check: "read", Status: CheckSkipped},
			CheckResult{Check: "write", Status: CheckSkipped},
		)
		res.Summary = msg
		return res
	}
	defer ae.cleanup()

	// 3 & 4. Auth + Read (git ls-remote)
	t2 := time.Now()
	if _, err := d.runGit(ctx, "", ae, creds, "ls-remote", cfg.URL); err != nil {
		msg := creds.Scrub(err.Error())
		if errors.Is(err, ErrAuthFailed) {
			res.Checks = append(res.Checks,
				CheckResult{Check: "auth", Status: CheckFail, DurationMs: time.Since(t2).Milliseconds(), Message: "authentication failed", Detail: msg},
				CheckResult{Check: "read", Status: CheckSkipped},
				CheckResult{Check: "write", Status: CheckSkipped},
			)
		} else {
			res.Checks = append(res.Checks,
				CheckResult{Check: "auth", Status: CheckPass, DurationMs: time.Since(t2).Milliseconds(), Message: "credentials accepted"},
				CheckResult{Check: "read", Status: CheckFail, DurationMs: time.Since(t2).Milliseconds(), Message: "git ls-remote failed", Detail: msg},
				CheckResult{Check: "write", Status: CheckSkipped},
			)
		}
		res.Summary = msg
		return res
	}
	res.Checks = append(res.Checks,
		CheckResult{Check: "auth", Status: CheckPass, DurationMs: time.Since(t2).Milliseconds(), Message: "authentication succeeded"},
		CheckResult{Check: "read", Status: CheckPass, DurationMs: time.Since(t2).Milliseconds(), Message: "git ls-remote succeeded"},
	)

	// 5. Write (push refs/guildhall/connectivity-test/<ts> then delete it)
	t3 := time.Now()
	scratch, cleanupScratch, err := d.makeScratchDir()
	if err != nil {
		msg := err.Error()
		res.Checks = append(res.Checks, CheckResult{Check: "write", Status: CheckFail, DurationMs: time.Since(t3).Milliseconds(), Message: msg})
		res.Summary = msg
		return res
	}
	defer cleanupScratch()

	testRef := fmt.Sprintf("refs/guildhall/connectivity-test/%d", d.now().UTC().UnixMilli())
	if _, err := d.runGit(ctx, scratch, ae, creds, "init", "-q"); err != nil {
		msg := err.Error()
		res.Checks = append(res.Checks, CheckResult{Check: "write", Status: CheckFail, DurationMs: time.Since(t3).Milliseconds(), Message: msg})
		res.Summary = msg
		return res
	}
	if _, err := d.runGit(ctx, scratch, ae, creds, "commit", "--allow-empty", "-m", "guildhall connectivity test"); err != nil {
		msg := err.Error()
		res.Checks = append(res.Checks, CheckResult{Check: "write", Status: CheckFail, DurationMs: time.Since(t3).Milliseconds(), Message: msg})
		res.Summary = msg
		return res
	}
	if _, err := d.runGit(ctx, scratch, ae, creds, "push", cfg.URL, "HEAD:"+testRef); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks, CheckResult{Check: "write", Status: CheckFail, DurationMs: time.Since(t3).Milliseconds(), Message: "push test ref failed", Detail: msg})
		res.Summary = msg
		return res
	}
	if _, err := d.runGit(ctx, scratch, ae, creds, "push", cfg.URL, ":"+testRef); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks, CheckResult{Check: "write", Status: CheckFail, DurationMs: time.Since(t3).Milliseconds(), Message: "delete test ref failed", Detail: msg})
		res.Summary = msg
		return res
	}
	res.Checks = append(res.Checks, CheckResult{
		Check:      "write",
		Status:     CheckPass,
		DurationMs: time.Since(t3).Milliseconds(),
		Message:    "pushed and deleted connectivity test ref",
	})
	res.OK = true
	res.Summary = "git checks passed"
	return res
}

// PutObject writes an encrypted backup object to its orphan branch, enforcing the 200 MiB cap
// and splitting files larger than ChunkBytes (default 50 MiB).
func (d *GitDriver) PutObject(ctx context.Context, spec TargetSpec, creds Credentials, key string, r io.Reader, size int64) error {
	if err := ParseConfig(&spec); err != nil {
		return err
	}
	cfg := *spec.Git
	maxBytes := cfg.MaxSetBytes
	if maxBytes <= 0 {
		maxBytes = DefaultGitMaxSetBytes
	}
	if size > maxBytes {
		return fmt.Errorf("%w: object %s is %d bytes (limit %d bytes)", ErrSetTooLarge, key, size, maxBytes)
	}
	branch, relFile, err := gitBranchAndFile(spec.HubID, key)
	if err != nil {
		return err
	}
	ae, err := d.prepareGitAuth(cfg, creds)
	if err != nil {
		return err
	}
	defer ae.cleanup()

	scratch, cleanupScratch, err := d.makeScratchDir()
	if err != nil {
		return err
	}
	defer cleanupScratch()

	if _, err := d.runGit(ctx, scratch, ae, creds, "init", "-q"); err != nil {
		return err
	}
	// If the branch already exists on remote, fetch it shallowly so multiple objects in the same set coexist.
	if _, ferr := d.runGit(ctx, scratch, ae, creds, "fetch", "--depth=1", cfg.URL, "refs/heads/"+branch+":refs/heads/"+branch); ferr == nil {
		if _, cerr := d.runGit(ctx, scratch, ae, creds, "checkout", "-q", branch); cerr != nil {
			return cerr
		}
	} else {
		if _, cerr := d.runGit(ctx, scratch, ae, creds, "checkout", "--orphan", branch); cerr != nil {
			return cerr
		}
	}

	// Remove any previous single/chunked version of relFile before writing the new one.
	if err := removeGitObjectFiles(scratch, relFile); err != nil {
		return err
	}

	// Stream r into scratch, splitting into ChunkBytes pieces if needed while enforcing maxBytes.
	written, err := d.writePossiblyChunked(ctx, scratch, relFile, r, maxBytes)
	if err != nil {
		return err
	}
	// Check cumulative working-tree payload size does not exceed maxBytes.
	totalBytes, err := workingTreePayloadBytes(scratch)
	if err != nil {
		return err
	}
	if totalBytes > maxBytes {
		return fmt.Errorf("%w: set branch %s is %d bytes (limit %d bytes)", ErrSetTooLarge, branch, totalBytes, maxBytes)
	}
	_ = written

	if _, err := d.runGit(ctx, scratch, ae, creds, "add", "-A"); err != nil {
		return err
	}
	if _, err := d.runGit(ctx, scratch, ae, creds, "commit", "--allow-empty", "-m", "guildhall backup "+key); err != nil {
		return err
	}
	if _, err := d.runGit(ctx, scratch, ae, creds, "push", cfg.URL, "HEAD:refs/heads/"+branch); err != nil {
		return err
	}
	return nil
}

func (d *GitDriver) writePossiblyChunked(ctx context.Context, root, relFile string, r io.Reader, maxBytes int64) (int64, error) {
	dst := filepath.Join(root, filepath.FromSlash(relFile))
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return 0, err
	}
	// Read up to chunkBytes + 1 into the first part to decide whether splitting is needed.
	limited := io.LimitReader(r, maxBytes+1)
	firstPath := dst
	f, err := os.OpenFile(firstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := copyContext(ctx, f, io.LimitReader(limited, d.chunkBytes))
	cerr := f.Close()
	if err != nil || cerr != nil {
		return n, errors.Join(err, cerr)
	}
	// Probe for 1 more byte to see if the stream exceeds ChunkBytes.
	var peek [1]byte
	pn, perr := limited.Read(peek[:])
	if pn == 0 && (perr == nil || errors.Is(perr, io.EOF)) {
		return n, nil
	}
	if perr != nil && !errors.Is(perr, io.EOF) {
		return n, perr
	}
	// Exceeds ChunkBytes: promote first file to .part000 and stream remaining chunks.
	part0 := dst + ".part000"
	if err := os.Rename(firstPath, part0); err != nil {
		return n, err
	}
	parts := []string{filepath.Base(part0)}
	total := n
	rem := io.MultiReader(bytes.NewReader(peek[:pn]), limited)
	for idx := 1; ; idx++ {
		if total > maxBytes {
			return total, fmt.Errorf("%w: exceeds %d bytes", ErrSetTooLarge, maxBytes)
		}
		partPath := fmt.Sprintf("%s.part%03d", dst, idx)
		pf, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return total, err
		}
		cn, cerr := copyContext(ctx, pf, io.LimitReader(rem, d.chunkBytes))
		clerr := pf.Close()
		if cerr != nil || clerr != nil {
			return total, errors.Join(cerr, clerr)
		}
		if cn == 0 {
			_ = os.Remove(partPath)
			break
		}
		total += cn
		if total > maxBytes {
			return total, fmt.Errorf("%w: exceeds %d bytes", ErrSetTooLarge, maxBytes)
		}
		parts = append(parts, filepath.Base(partPath))
		if cn < d.chunkBytes {
			break
		}
	}
	manifestBytes, err := json.Marshal(gitChunkManifest{TotalSize: total, Parts: parts})
	if err != nil {
		return total, err
	}
	if err := os.WriteFile(dst+".parts.json", manifestBytes, 0o600); err != nil {
		return total, err
	}
	return total, nil
}

func removeGitObjectFiles(root, relFile string) error {
	dst := filepath.Join(root, filepath.FromSlash(relFile))
	_ = os.Remove(dst)
	if raw, err := os.ReadFile(dst + ".parts.json"); err == nil {
		var cm gitChunkManifest
		if json.Unmarshal(raw, &cm) == nil {
			for _, p := range cm.Parts {
				_ = os.Remove(filepath.Join(filepath.Dir(dst), p))
			}
		}
		_ = os.Remove(dst + ".parts.json")
	}
	return nil
}

func workingTreePayloadBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		total += fi.Size()
		return nil
	})
	return total, err
}

// GetObject fetches the object's branch shallowly and streams the file (reassembling chunks if split) into w.
func (d *GitDriver) GetObject(ctx context.Context, spec TargetSpec, creds Credentials, key string, w io.Writer) error {
	if err := ParseConfig(&spec); err != nil {
		return err
	}
	cfg := *spec.Git
	branch, relFile, err := gitBranchAndFile(spec.HubID, key)
	if err != nil {
		return err
	}
	ae, err := d.prepareGitAuth(cfg, creds)
	if err != nil {
		return err
	}
	defer ae.cleanup()

	scratch, cleanupScratch, err := d.makeScratchDir()
	if err != nil {
		return err
	}
	defer cleanupScratch()

	if _, err := d.runGit(ctx, scratch, ae, creds, "init", "-q"); err != nil {
		return err
	}
	if _, err := d.runGit(ctx, scratch, ae, creds, "fetch", "--depth=1", cfg.URL, "refs/heads/"+branch+":refs/heads/"+branch); err != nil {
		return fmt.Errorf("%w: branch %s: %v", ErrNotFound, branch, err)
	}
	if _, err := d.runGit(ctx, scratch, ae, creds, "checkout", "-q", branch); err != nil {
		return err
	}

	src := filepath.Join(scratch, filepath.FromSlash(relFile))
	if raw, err := os.ReadFile(src + ".parts.json"); err == nil {
		var cm gitChunkManifest
		if err := json.Unmarshal(raw, &cm); err != nil {
			return fmt.Errorf("targets: parse git chunk manifest: %w", err)
		}
		for _, partName := range cm.Parts {
			partPath := filepath.Join(filepath.Dir(src), partName)
			if err := streamReadFile(ctx, partPath, w); err != nil {
				return err
			}
		}
		return nil
	}
	return streamReadFile(ctx, src, w)
}

// ListObjects enumerates matching backup branches via `git ls-remote` and lists their files.
func (d *GitDriver) ListObjects(ctx context.Context, spec TargetSpec, creds Credentials, prefix string) ([]ObjectInfo, error) {
	if err := ParseConfig(&spec); err != nil {
		return nil, err
	}
	cfg := *spec.Git
	ae, err := d.prepareGitAuth(cfg, creds)
	if err != nil {
		return nil, err
	}
	defer ae.cleanup()

	id := strings.TrimSpace(spec.HubID)
	if id == "" {
		id = "default"
	}
	refPattern := fmt.Sprintf("refs/heads/backups/%s/*", id)
	out, err := d.runGit(ctx, "", ae, creds, "ls-remote", "--heads", cfg.URL, refPattern)
	if err != nil {
		return nil, err
	}
	var branches []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if strings.HasPrefix(fields[1], "refs/heads/") {
			branches = append(branches, strings.TrimPrefix(fields[1], "refs/heads/"))
		}
	}
	if len(branches) == 0 {
		return nil, nil
	}

	scratch, cleanupScratch, err := d.makeScratchDir()
	if err != nil {
		return nil, err
	}
	defer cleanupScratch()
	if _, err := d.runGit(ctx, scratch, ae, creds, "init", "-q"); err != nil {
		return nil, err
	}

	normPrefix := strings.TrimPrefix(strings.TrimSpace(prefix), "/")
	var objects []ObjectInfo
	for _, br := range branches {
		if _, err := d.runGit(ctx, scratch, ae, creds, "fetch", "--depth=1", cfg.URL, "refs/heads/"+br+":refs/heads/"+br); err != nil {
			return nil, err
		}
		treeOut, err := d.runGit(ctx, scratch, ae, creds, "ls-tree", "-r", "-l", br)
		if err != nil {
			return nil, err
		}
		// Track chunked objects so parts are coalesced into their logical key.
		chunked := map[string]int64{}
		partFiles := map[string]bool{}
		type rawEntry struct {
			path string
			size int64
		}
		var entries []rawEntry
		for _, line := range strings.Split(treeOut, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			meta, relPath, ok := strings.Cut(line, "\t")
			if !ok {
				continue
			}
			metaFields := strings.Fields(meta)
			var sz int64
			if len(metaFields) >= 4 {
				sz, _ = strconv.ParseInt(metaFields[3], 10, 64)
			}
			entries = append(entries, rawEntry{path: relPath, size: sz})
		}
		for _, e := range entries {
			if strings.HasSuffix(e.path, ".parts.json") {
				rawManifest, merr := d.runGit(ctx, scratch, ae, creds, "show", br+":"+e.path)
				if merr == nil {
					var cm gitChunkManifest
					if json.Unmarshal([]byte(rawManifest), &cm) == nil {
						logical := strings.TrimSuffix(e.path, ".parts.json")
						chunked[logical] = cm.TotalSize
						dir := filepath.Dir(logical)
						for _, p := range cm.Parts {
							if dir == "." {
								partFiles[p] = true
							} else {
								partFiles[filepath.ToSlash(filepath.Join(dir, p))] = true
							}
						}
						partFiles[e.path] = true
					}
				}
			}
		}
		for logical, sz := range chunked {
			key, ok := gitKeyFromBranchAndFile(spec.HubID, br, logical)
			if ok && (normPrefix == "" || strings.HasPrefix(key, normPrefix)) {
				objects = append(objects, ObjectInfo{Key: key, Size: sz})
			}
		}
		for _, e := range entries {
			if partFiles[e.path] {
				continue
			}
			key, ok := gitKeyFromBranchAndFile(spec.HubID, br, e.path)
			if ok && (normPrefix == "" || strings.HasPrefix(key, normPrefix)) {
				objects = append(objects, ObjectInfo{Key: key, Size: e.size})
			}
		}
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })
	return objects, nil
}

// DeleteObject removes a file from its backup branch; if the branch becomes empty, deletes the branch
// from the remote repository (Master Plan C22).
func (d *GitDriver) DeleteObject(ctx context.Context, spec TargetSpec, creds Credentials, key string) error {
	if err := ParseConfig(&spec); err != nil {
		return err
	}
	cfg := *spec.Git
	branch, relFile, err := gitBranchAndFile(spec.HubID, key)
	if err != nil {
		return err
	}
	ae, err := d.prepareGitAuth(cfg, creds)
	if err != nil {
		return err
	}
	defer ae.cleanup()

	scratch, cleanupScratch, err := d.makeScratchDir()
	if err != nil {
		return err
	}
	defer cleanupScratch()

	if _, err := d.runGit(ctx, scratch, ae, creds, "init", "-q"); err != nil {
		return err
	}
	if _, ferr := d.runGit(ctx, scratch, ae, creds, "fetch", "--depth=1", cfg.URL, "refs/heads/"+branch+":refs/heads/"+branch); ferr != nil {
		return nil // already absent
	}
	if _, err := d.runGit(ctx, scratch, ae, creds, "checkout", "-q", branch); err != nil {
		return err
	}
	if err := removeGitObjectFiles(scratch, relFile); err != nil {
		return err
	}
	remBytes, err := workingTreePayloadBytes(scratch)
	if err != nil {
		return err
	}
	if remBytes == 0 {
		// Entire set/test branch is now empty: delete the remote branch.
		if _, err := d.runGit(ctx, scratch, ae, creds, "push", cfg.URL, ":refs/heads/"+branch); err != nil {
			return err
		}
		return nil
	}
	if _, err := d.runGit(ctx, scratch, ae, creds, "add", "-A"); err != nil {
		return err
	}
	if _, err := d.runGit(ctx, scratch, ae, creds, "commit", "--allow-empty", "-m", "guildhall delete "+key); err != nil {
		return err
	}
	if _, err := d.runGit(ctx, scratch, ae, creds, "push", cfg.URL, "HEAD:refs/heads/"+branch); err != nil {
		return err
	}
	return nil
}
