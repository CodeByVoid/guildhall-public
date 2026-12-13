//go:build cgo

package devinfo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// GitAuthMaterial holds ephemeral credentials for one Git transport call (never written to .git/config).
type GitAuthMaterial struct {
	Kind       RemoteAuthKind // github_app, https_token, ssh_deploy_key, or empty for local/unauthenticated
	Secret     secrets.Secret // HTTPS bearer/install token or SSH private key PEM
	SSHHostKey string         // optional pinned known_hosts line or fingerprint
}

// Zero wipes Secret bytes from memory.
func (m *GitAuthMaterial) Zero() {
	if m != nil {
		m.Secret.Zero()
	}
}

// MirrorWorkspace manages the hub's local bare mirror of guild-devinfo (`$GH/repos/_devinfo/guild-devinfo.git`,
// Master Plan C17, Dev Plan §21.16) plus ephemeral worktrees and auth helpers without ever calling os.RemoveAll
// or persisting credentials into `.git/config`.
type MirrorWorkspace struct {
	barePath   string
	runDir     string
	gitBin     string
	cleaner    ScratchCleaner
	mirrorLock sync.Mutex
}

// MirrorWorkspaceConfig configures MirrorWorkspace.
type MirrorWorkspaceConfig struct {
	BarePath string // required: path to bare mirror (e.g. $GH/repos/_devinfo/guild-devinfo.git)
	RunDir   string // optional: directory for ephemeral auth & worktree roots (defaults to sibling of BarePath)
	GitBin   string // optional: defaults to "git"
	Cleaner  ScratchCleaner
}

// NewMirrorWorkspace constructs a MirrorWorkspace.
func NewMirrorWorkspace(cfg MirrorWorkspaceConfig) (*MirrorWorkspace, error) {
	barePath := strings.TrimSpace(cfg.BarePath)
	if barePath == "" {
		return nil, errors.New("devinfo: bare mirror path is required")
	}
	runDir := strings.TrimSpace(cfg.RunDir)
	if runDir == "" {
		runDir = filepath.Join(filepath.Dir(barePath), ".devinfo-run")
	}
	gitBin := strings.TrimSpace(cfg.GitBin)
	if gitBin == "" {
		gitBin = "git"
	}
	return &MirrorWorkspace{
		barePath: barePath,
		runDir:   runDir,
		gitBin:   gitBin,
		cleaner:  cfg.Cleaner,
	}, nil
}

// BarePath returns the path to the local bare devinfo mirror.
func (m *MirrorWorkspace) BarePath() string { return m.barePath }

// EnsureMirror initializes the local bare mirror if it does not yet exist.
func (m *MirrorWorkspace) EnsureMirror(ctx context.Context) error {
	m.mirrorLock.Lock()
	defer m.mirrorLock.Unlock()
	return m.ensureMirrorLocked(ctx)
}

func (m *MirrorWorkspace) ensureMirrorLocked(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(m.barePath, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(m.barePath, 0o700); err != nil {
		return fmt.Errorf("devinfo: create mirror directory: %w", err)
	}
	if _, err := m.runGit(ctx, m.barePath, nil, nil, "init", "--bare"); err != nil {
		return fmt.Errorf("devinfo: git init --bare: %w", err)
	}
	return nil
}

// FetchMainAndMatch fetches `main` (configured MainBranch) and all `match/*` refs from remote into the
// bare mirror without writing credentials into `.git/config`. Returns the fetched main commit SHA and a
// map of Apple team ID -> `match/<TEAM>` commit SHA.
func (m *MirrorWorkspace) FetchMainAndMatch(ctx context.Context, remote RemoteConfig, auth GitAuthMaterial) (string, map[string]string, error) {
	if err := remote.Validate(); err != nil {
		return "", nil, err
	}
	m.mirrorLock.Lock()
	defer m.mirrorLock.Unlock()

	if err := m.ensureMirrorLocked(ctx); err != nil {
		return "", nil, err
	}

	mainBranch := remote.EffectiveMainBranch()
	matchPrefix := remote.EffectiveMatchPrefix()
	mainRef := "refs/heads/" + mainBranch
	matchRefGlob := "refs/heads/" + matchPrefix + "*"

	ephem, err := m.prepareAuth(remote.URL, auth)
	if err != nil {
		return "", nil, err
	}
	defer ephem.Cleanup()

	// Fetch main strictly first.
	fetchArgs := append(ephem.gitConfigArgs(), "fetch", "--no-tags", "--force", remote.URL, "+"+mainRef+":"+mainRef)
	if _, err := m.runGit(ctx, m.barePath, ephem.extraEnv(), scrubSecrets(auth), fetchArgs...); err != nil {
		return "", nil, fmt.Errorf("devinfo: fetch %s: %w", mainBranch, err)
	}

	mainOut, err := m.runGit(ctx, m.barePath, nil, nil, "rev-parse", "--verify", mainRef+"^{commit}")
	if err != nil {
		return "", nil, fmt.Errorf("devinfo: resolve fetched %s: %w", mainBranch, err)
	}
	mainSHA := strings.TrimSpace(mainOut)

	// Discover any match/* branches on remote via ls-remote and fetch each one cleanly.
	lsArgs := append(ephem.gitConfigArgs(), "ls-remote", "--heads", remote.URL, matchRefGlob)
	lsOut, lsErr := m.runGit(ctx, m.barePath, ephem.extraEnv(), scrubSecrets(auth), lsArgs...)
	matchCommits := make(map[string]string)
	if lsErr == nil {
		refspecs := make([]string, 0)
		for _, line := range strings.Split(strings.TrimSpace(lsOut), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			sha, ref := fields[0], fields[1]
			if !strings.HasPrefix(ref, "refs/heads/"+matchPrefix) {
				continue
			}
			teamKey := strings.TrimPrefix(ref, "refs/heads/"+matchPrefix)
			if teamKey == "" || strings.Contains(teamKey, "/") {
				continue
			}
			matchCommits[teamKey] = sha
			refspecs = append(refspecs, "+"+ref+":"+ref)
		}
		if len(refspecs) > 0 {
			mArgs := append(ephem.gitConfigArgs(), "fetch", "--no-tags", "--force", remote.URL)
			mArgs = append(mArgs, refspecs...)
			if _, ferr := m.runGit(ctx, m.barePath, ephem.extraEnv(), scrubSecrets(auth), mArgs...); ferr != nil {
				return "", nil, fmt.Errorf("devinfo: fetch match branches: %w", ferr)
			}
		}
	}

	return mainSHA, matchCommits, nil
}

// FetchPRCommit fetches a PR's head (and optional base) into the bare mirror so `devinfo.Verify`
// can inspect headSHA and optional `baseSHA..headSHA` scan range without mutating `.git/config`.
func (m *MirrorWorkspace) FetchPRCommit(ctx context.Context, remote RemoteConfig, auth GitAuthMaterial, pr PullRequest) error {
	if err := remote.Validate(); err != nil {
		return err
	}
	m.mirrorLock.Lock()
	defer m.mirrorLock.Unlock()

	if err := m.ensureMirrorLocked(ctx); err != nil {
		return err
	}

	ephem, err := m.prepareAuth(remote.URL, auth)
	if err != nil {
		return err
	}
	defer ephem.Cleanup()

	// Collect candidate refspecs to fetch: headRef (if safe), refs/pull/<n>/head, and baseRef.
	tryRefs := make([]string, 0, 4)
	if ref := strings.TrimSpace(pr.HeadRef); ref != "" && isSafeGitBranchName(ref) {
		tryRefs = append(tryRefs, "+refs/heads/"+ref+":refs/devinfo-pr/"+fmt.Sprintf("%d", pr.Number)+"/head")
	}
	if pr.Number > 0 {
		tryRefs = append(tryRefs, fmt.Sprintf("+refs/pull/%d/head:refs/devinfo-pr/%d/head", pr.Number, pr.Number))
	}
	if baseRef := strings.TrimSpace(pr.BaseRef); baseRef != "" && isSafeGitBranchName(baseRef) {
		tryRefs = append(tryRefs, "+refs/heads/"+baseRef+":refs/heads/"+baseRef)
	}

	var lastErr error
	fetchedHead := false
	for _, spec := range tryRefs {
		args := append(ephem.gitConfigArgs(), "fetch", "--no-tags", "--force", remote.URL, spec)
		if _, err := m.runGit(ctx, m.barePath, ephem.extraEnv(), scrubSecrets(auth), args...); err == nil {
			if strings.Contains(spec, "/head") {
				fetchedHead = true
			}
		} else {
			lastErr = err
		}
	}

	// If headSHA is still not locally present (e.g. detached or PR ref only), try fetching SHA directly.
	headSHA := strings.TrimSpace(pr.HeadSHA)
	if headSHA != "" {
		if _, err := m.runGit(ctx, m.barePath, nil, nil, "rev-parse", "--verify", headSHA+"^{commit}"); err != nil {
			args := append(ephem.gitConfigArgs(), "fetch", "--no-tags", remote.URL, headSHA)
			if _, ferr := m.runGit(ctx, m.barePath, ephem.extraEnv(), scrubSecrets(auth), args...); ferr != nil {
				if lastErr != nil {
					return fmt.Errorf("devinfo: fetch PR #%d commit %s: %w (prior: %v)", pr.Number, shortSHA(headSHA), ferr, lastErr)
				}
				return fmt.Errorf("devinfo: fetch PR #%d commit %s: %w", pr.Number, shortSHA(headSHA), ferr)
			}
		}
		return nil
	}
	if !fetchedHead && lastErr != nil {
		return fmt.Errorf("devinfo: fetch PR #%d: %w", pr.Number, lastErr)
	}
	return nil
}

// CommitExists reports whether commitSHA exists as a commit object in the local bare mirror.
func (m *MirrorWorkspace) CommitExists(ctx context.Context, commitSHA string) bool {
	sha := strings.TrimSpace(commitSHA)
	if sha == "" {
		return false
	}
	m.mirrorLock.Lock()
	defer m.mirrorLock.Unlock()
	if _, err := os.Stat(filepath.Join(m.barePath, "HEAD")); err != nil {
		return false
	}
	_, err := m.runGit(ctx, m.barePath, nil, nil, "rev-parse", "--verify", sha+"^{commit}")
	return err == nil
}

// ReadFileAtCommit reads a file from the local bare mirror at commitSHA via `git show`.
func (m *MirrorWorkspace) ReadFileAtCommit(ctx context.Context, commitSHA, relPath string) ([]byte, bool, error) {
	sha := strings.TrimSpace(commitSHA)
	p := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(relPath)), "./")
	if sha == "" || p == "" || strings.Contains(p, "..") || strings.HasPrefix(p, "/") {
		return nil, false, fmt.Errorf("devinfo: invalid git show target %q:%q", sha, relPath)
	}
	m.mirrorLock.Lock()
	defer m.mirrorLock.Unlock()
	if _, err := os.Stat(filepath.Join(m.barePath, "HEAD")); err != nil {
		return nil, false, nil
	}
	out, err := m.runGitRaw(ctx, m.barePath, nil, nil, "show", sha+":"+p)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "does not exist") || strings.Contains(msg, "exists on disk, but not in") || strings.Contains(msg, "invalid object name") {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("devinfo: read %s at %s: %w", p, shortSHA(sha), err)
	}
	return out, true, nil
}

// WithTempWorktree checks out commitSHA into an isolated detached worktree under RunDir, executes fn,
// and cleanly removes the worktree via `git worktree remove --force` + `git worktree prune`
// (NEVER calling os.RemoveAll).
func (m *MirrorWorkspace) WithTempWorktree(ctx context.Context, commitSHA string, fn func(wtDir string) error) error {
	sha := strings.TrimSpace(commitSHA)
	if sha == "" {
		return errors.New("devinfo: commit SHA is required for temp worktree")
	}

	wtRoot := filepath.Join(m.runDir, "worktrees")
	if err := os.MkdirAll(wtRoot, 0o700); err != nil {
		return fmt.Errorf("devinfo: create worktree root: %w", err)
	}
	nonce, err := randomHexNonce(12)
	if err != nil {
		return err
	}
	wtDir := filepath.Join(wtRoot, "wt-"+nonce)

	m.mirrorLock.Lock()
	if err := m.ensureMirrorLocked(ctx); err != nil {
		m.mirrorLock.Unlock()
		return err
	}
	_, addErr := m.runGit(ctx, m.barePath, nil, nil, "worktree", "add", "--detach", wtDir, sha)
	m.mirrorLock.Unlock()
	if addErr != nil {
		m.cleanupWorktree(context.Background(), wtDir)
		return fmt.Errorf("devinfo: checkout worktree at %s: %w", shortSHA(sha), addErr)
	}
	defer m.cleanupWorktree(context.Background(), wtDir)

	return fn(wtDir)
}

func (m *MirrorWorkspace) cleanupWorktree(ctx context.Context, wtDir string) {
	m.mirrorLock.Lock()
	defer m.mirrorLock.Unlock()
	_, _ = m.runGit(ctx, m.barePath, nil, nil, "worktree", "remove", "--force", wtDir)
	_, _ = m.runGit(ctx, m.barePath, nil, nil, "worktree", "prune")
	if _, err := os.Stat(wtDir); err == nil {
		if m.cleaner != nil {
			_ = m.cleaner.RemoveScratchDir(wtDir)
		} else {
			_ = os.Remove(wtDir)
		}
	}
}

// LSRemoteRef queries remote for the SHA of ref (e.g. "refs/heads/proposal/...") without writing credentials to `.git/config`.
func (m *MirrorWorkspace) LSRemoteRef(ctx context.Context, remote RemoteConfig, auth GitAuthMaterial, ref string) (string, error) {
	if err := remote.Validate(); err != nil {
		return "", err
	}
	m.mirrorLock.Lock()
	defer m.mirrorLock.Unlock()
	if err := m.ensureMirrorLocked(ctx); err != nil {
		return "", err
	}
	ephem, err := m.prepareAuth(remote.URL, auth)
	if err != nil {
		return "", err
	}
	defer ephem.Cleanup()

	args := append(ephem.gitConfigArgs(), "ls-remote", remote.URL, ref)
	out, err := m.runGit(ctx, m.barePath, ephem.extraEnv(), scrubSecrets(auth), args...)
	if err != nil {
		return "", fmt.Errorf("devinfo: ls-remote %s: %w", ref, err)
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == ref {
			return fields[0], nil
		}
	}
	return "", nil
}

// PushWorktreeHEAD pushes HEAD of worktreeDir to `refs/heads/<remoteBranch>` on remote using ephemeral
// credentials and classifies transport failures per Master Plan C19 (retryable pre-send, permanent 4xx,
// uncertain timeout/5xx/mid-transfer).
func (m *MirrorWorkspace) PushWorktreeHEAD(ctx context.Context, remote RemoteConfig, auth GitAuthMaterial, worktreeDir, remoteBranch string) error {
	if err := remote.Validate(); err != nil {
		return &outbox.PermanentError{Err: err}
	}
	ephem, err := m.prepareAuth(remote.URL, auth)
	if err != nil {
		return &outbox.PermanentError{Err: err}
	}
	defer ephem.Cleanup()

	refspec := "HEAD:refs/heads/" + remoteBranch
	args := append(ephem.gitConfigArgs(), "push", "--no-verify", remote.URL, refspec)
	cmd := exec.CommandContext(ctx, m.gitBin, args...)
	cmd.Dir = worktreeDir
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	env = append(env, ephem.extraEnv()...)
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr == nil {
		return nil
	}

	errText := strings.TrimSpace(stderr.String())
	if errText == "" {
		errText = strings.TrimSpace(stdout.String())
	}
	if !auth.Secret.IsEmpty() {
		errText = secrets.ScrubString(errText, auth.Secret)
	}
	return classifyGitPushError(ctx, refspec, runErr, errText)
}

func classifyGitPushError(ctx context.Context, refspec string, runErr error, errText string) error {
	baseErr := fmt.Errorf("devinfo git push %s failed: %s", refspec, errText)
	if errText == "" {
		baseErr = fmt.Errorf("devinfo git push %s failed: %w", refspec, runErr)
	}
	if ctx.Err() != nil {
		return &outbox.UncertainError{Err: baseErr}
	}
	lower := strings.ToLower(errText)
	if strings.Contains(lower, "could not resolve host") ||
		strings.Contains(lower, "failed to connect") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "temporary failure in name resolution") {
		return &outbox.RetryableError{Err: baseErr, NoEffect: true}
	}
	if strings.Contains(lower, "authentication failed") ||
		strings.Contains(lower, "invalid username or password") ||
		strings.Contains(lower, "returned error: 401") ||
		strings.Contains(lower, "returned error: 403") ||
		strings.Contains(lower, "returned error: 404") ||
		strings.Contains(lower, "repository not found") ||
		strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "non-fast-forward") ||
		strings.Contains(lower, "[rejected]") ||
		strings.Contains(lower, "[remote rejected]") ||
		strings.Contains(lower, "src refspec") {
		return &outbox.PermanentError{Err: baseErr}
	}
	return &outbox.UncertainError{Err: baseErr}
}

// runGit executes a git command and returns UTF-8 stdout, scrubbing any provided secrets from errors.
func (m *MirrorWorkspace) runGit(ctx context.Context, dir string, extraEnv []string, toScrub []secrets.Secret, args ...string) (string, error) {
	raw, err := m.runGitRaw(ctx, dir, extraEnv, toScrub, args...)
	return string(raw), err
}

func (m *MirrorWorkspace) runGitRaw(ctx context.Context, dir string, extraEnv []string, toScrub []secrets.Secret, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, m.gitBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	env = append(env, extraEnv...)
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText == "" {
			errText = strings.TrimSpace(stdout.String())
		}
		if len(toScrub) > 0 {
			errText = secrets.ScrubString(errText, toScrub...)
		}
		if errText != "" {
			return nil, fmt.Errorf("git %s: %s (%w)", firstArg(args), errText, err)
		}
		return nil, fmt.Errorf("git %s: %w", firstArg(args), err)
	}
	return stdout.Bytes(), nil
}

func firstArg(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

func scrubSecrets(auth GitAuthMaterial) []secrets.Secret {
	if auth.Secret.IsEmpty() {
		return nil
	}
	return []secrets.Secret{auth.Secret}
}

// ephemeralGitAuth holds a mode-0700 temp directory under RunDir with mode-0600 credentials and
// mode-0700 helper scripts. Cleanup zeroes every secret file and removes each file + dir via os.Remove
// (NEVER os.RemoveAll).
type ephemeralGitAuth struct {
	dir            string
	secretPath     string
	helperPath     string
	askPath        string
	knownHostsPath string
	sshCmd         string
}

func (m *MirrorWorkspace) prepareAuth(remoteURL string, auth GitAuthMaterial) (*ephemeralGitAuth, error) {
	if auth.Secret.IsEmpty() {
		return nil, nil
	}
	if isHTTPURL(remoteURL) && (auth.Kind == RemoteAuthGitHubApp || auth.Kind == RemoteAuthHTTPSToken || auth.Kind == "") {
		return m.prepareHTTPSAuth(auth.Secret)
	}
	if !isHTTPURL(remoteURL) && auth.Kind == RemoteAuthSSHDeployKey && !isLocalPathURL(remoteURL) {
		return m.prepareSSHAuth(auth.Secret, auth.SSHHostKey)
	}
	return nil, nil
}

func (m *MirrorWorkspace) prepareHTTPSAuth(token secrets.Secret) (*ephemeralGitAuth, error) {
	authRoot := filepath.Join(m.runDir, "auth")
	if err := os.MkdirAll(authRoot, 0o700); err != nil {
		return nil, fmt.Errorf("devinfo: ensure auth dir: %w", err)
	}
	nonce, err := randomHexNonce(12)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(authRoot, "https-"+nonce)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("devinfo: create https auth dir: %w", err)
	}
	_ = os.Chmod(dir, 0o700)

	a := &ephemeralGitAuth{
		dir:        dir,
		secretPath: filepath.Join(dir, "token"),
		helperPath: filepath.Join(dir, "credential-helper"),
		askPath:    filepath.Join(dir, "askpass"),
	}

	tokBytes := token.Bytes()
	defer secrets.ZeroBytes(tokBytes)
	if err := os.WriteFile(a.secretPath, tokBytes, 0o600); err != nil {
		a.Cleanup()
		return nil, fmt.Errorf("devinfo: write ephemeral token: %w", err)
	}
	_ = os.Chmod(a.secretPath, 0o600)

	quotedTok := posixShellQuote(a.secretPath)
	helperScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "get" ]; then
  printf 'username=x-access-token\n'
  printf 'password=%%s\n' "$(cat %s)"
fi
`, quotedTok)
	if err := os.WriteFile(a.helperPath, []byte(helperScript), 0o700); err != nil {
		a.Cleanup()
		return nil, fmt.Errorf("devinfo: write credential helper: %w", err)
	}
	_ = os.Chmod(a.helperPath, 0o700)

	askScript := fmt.Sprintf(`#!/bin/sh
case "$1" in
  *[Uu]sername*) printf 'x-access-token\n' ;;
  *) cat %s; printf '\n' ;;
esac
`, quotedTok)
	if err := os.WriteFile(a.askPath, []byte(askScript), 0o700); err != nil {
		a.Cleanup()
		return nil, fmt.Errorf("devinfo: write askpass script: %w", err)
	}
	_ = os.Chmod(a.askPath, 0o700)

	return a, nil
}

func (m *MirrorWorkspace) prepareSSHAuth(keyPEM secrets.Secret, hostKey string) (*ephemeralGitAuth, error) {
	authRoot := filepath.Join(m.runDir, "auth")
	if err := os.MkdirAll(authRoot, 0o700); err != nil {
		return nil, fmt.Errorf("devinfo: ensure auth dir: %w", err)
	}
	nonce, err := randomHexNonce(12)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(authRoot, "ssh-"+nonce)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("devinfo: create ssh auth dir: %w", err)
	}
	_ = os.Chmod(dir, 0o700)

	a := &ephemeralGitAuth{
		dir:        dir,
		secretPath: filepath.Join(dir, "id_ed25519"),
	}
	keyBytes := keyPEM.Bytes()
	defer secrets.ZeroBytes(keyBytes)
	if err := os.WriteFile(a.secretPath, keyBytes, 0o600); err != nil {
		a.Cleanup()
		return nil, fmt.Errorf("devinfo: write ephemeral ssh key: %w", err)
	}
	_ = os.Chmod(a.secretPath, 0o600)

	sshArgs := []string{
		"ssh",
		"-i", posixShellQuote(a.secretPath),
		"-o", "IdentitiesOnly=yes",
		"-o", "BatchMode=yes",
	}
	if hk := strings.TrimSpace(hostKey); hk != "" {
		a.knownHostsPath = filepath.Join(dir, "known_hosts")
		if err := os.WriteFile(a.knownHostsPath, []byte(hk+"\n"), 0o600); err != nil {
			a.Cleanup()
			return nil, fmt.Errorf("devinfo: write ephemeral known_hosts: %w", err)
		}
		sshArgs = append(sshArgs, "-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile="+posixShellQuote(a.knownHostsPath))
	} else {
		sshArgs = append(sshArgs, "-o", "StrictHostKeyChecking=accept-new")
	}
	a.sshCmd = strings.Join(sshArgs, " ")
	return a, nil
}

// Cleanup zeroes secret files and removes every file + directory with os.Remove (never os.RemoveAll).
func (a *ephemeralGitAuth) Cleanup() {
	if a == nil {
		return
	}
	if a.secretPath != "" {
		if info, err := os.Stat(a.secretPath); err == nil && info.Size() > 0 {
			zeros := make([]byte, info.Size())
			_ = os.WriteFile(a.secretPath, zeros, 0o600)
		}
		_ = os.Remove(a.secretPath)
	}
	if a.helperPath != "" {
		_ = os.Remove(a.helperPath)
	}
	if a.askPath != "" {
		_ = os.Remove(a.askPath)
	}
	if a.knownHostsPath != "" {
		_ = os.Remove(a.knownHostsPath)
	}
	if a.dir != "" {
		_ = os.Remove(a.dir)
	}
}

func (a *ephemeralGitAuth) gitConfigArgs() []string {
	if a == nil || a.helperPath == "" {
		return nil
	}
	return []string{
		"-c", "credential.helper=",
		"-c", "credential.helper=!" + posixShellQuote(a.helperPath),
		"-c", "core.askPass=" + a.askPath,
	}
}

func (a *ephemeralGitAuth) extraEnv() []string {
	if a == nil {
		return nil
	}
	var env []string
	if a.askPath != "" {
		env = append(env, "GIT_ASKPASS="+a.askPath)
	}
	if a.sshCmd != "" {
		env = append(env, "GIT_SSH_COMMAND="+a.sshCmd)
	}
	return env
}

func isHTTPURL(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "https://") || strings.HasPrefix(low, "http://")
}

func isLocalPathURL(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, "file://")
}

func posixShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func randomHexNonce(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("devinfo: generate nonce: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func isSafeGitBranchName(ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") {
		return false
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.ContainsAny(ref, " \t\r\n\\~^:?*[\x00") {
		return false
	}
	return true
}
