package signer

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

var reHexCommitSHA = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

// ValidateCommitSHA verifies sha is a safe git commit hex hash (no flags or shell metacharacters).
func ValidateCommitSHA(sha string) error {
	sha = strings.TrimSpace(sha)
	if !reHexCommitSHA.MatchString(sha) {
		return wrapWireError(ErrInvalidArgument, fmt.Sprintf("invalid devinfo commit SHA %q", sha), nil)
	}
	return nil
}

// DevinfoSnapshot provides read-only access to files in guild-devinfo at a single pinned commit.
type DevinfoSnapshot interface {
	CommitSHA() string
	ReadFile(relPath string) ([]byte, error)
	Exists(relPath string) bool
}

// RepoFetcher fetches a single pinned devinfo commit using a narrowed read-only token (R10).
type RepoFetcher interface {
	FetchCommit(ctx context.Context, commitSHA string, readToken secrets.Secret) (DevinfoSnapshot, error)
}

// GitRepoFetcher fetches an exact pinned commit into a bare mirror using git and reads
// encrypted files directly from git objects (`git show <sha>:<path>`) so no loose copies
// are written to regular disk. The GitHub App read token is NEVER placed in argv or logs.
type GitRepoFetcher struct {
	RemoteURL string
	MirrorDir string
	GitBinary string
}

// FetchCommit ensures the bare mirror contains commitSHA (fetching from RemoteURL when needed)
// and returns a git-object-backed DevinfoSnapshot pinned to commitSHA.
func (f *GitRepoFetcher) FetchCommit(ctx context.Context, commitSHA string, readToken secrets.Secret) (DevinfoSnapshot, error) {
	if err := ValidateCommitSHA(commitSHA); err != nil {
		return nil, err
	}
	if strings.TrimSpace(f.MirrorDir) == "" {
		return nil, wrapWireError(ErrDevinfoFetchFailed, "devinfo mirror directory is not configured", nil)
	}
	gitBin := strings.TrimSpace(f.GitBinary)
	if gitBin == "" {
		gitBin = "git"
	}
	mirror := filepath.Clean(f.MirrorDir)
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(mirror, 0o700); err != nil {
			return nil, wrapWireError(ErrDevinfoFetchFailed, "create devinfo mirror dir failed", err)
		}
		if _, err := runGitSafe(ctx, gitBin, mirror, readToken, "init", "--bare"); err != nil {
			return nil, wrapWireError(ErrDevinfoFetchFailed, "init bare devinfo mirror failed", err)
		}
	}

	// Check if pinned commit already exists in mirror; otherwise fetch it from remote.
	if _, err := runGitSafe(ctx, gitBin, mirror, readToken, "cat-file", "-e", commitSHA+"^{commit}"); err != nil {
		if strings.TrimSpace(f.RemoteURL) == "" {
			return nil, wrapWireError(ErrDevinfoFetchFailed, fmt.Sprintf("pinned commit %s not in mirror and remote URL is empty", commitSHA), err)
		}
		if _, ferr := runGitSafe(ctx, gitBin, mirror, readToken, "fetch", "--depth=1", f.RemoteURL, commitSHA); ferr != nil {
			// Fallback to full ref fetch if server disables direct SHA fetch.
			if _, ferr2 := runGitSafe(ctx, gitBin, mirror, readToken, "fetch", f.RemoteURL, "+refs/heads/main:refs/heads/main"); ferr2 != nil {
				return nil, wrapWireError(ErrDevinfoFetchFailed, fmt.Sprintf("fetch devinfo commit %s failed", commitSHA), ferr)
			}
		}
	}

	resolved, err := runGitSafe(ctx, gitBin, mirror, readToken, "rev-parse", "--verify", commitSHA+"^{commit}")
	if err != nil {
		return nil, wrapWireError(ErrDevinfoFetchFailed, fmt.Sprintf("pinned devinfo commit %s not found after fetch", commitSHA), err)
	}
	fullSHA := strings.TrimSpace(string(resolved))
	if !strings.HasPrefix(strings.ToLower(fullSHA), strings.ToLower(commitSHA)) {
		return nil, wrapWireError(ErrDevinfoFetchFailed, fmt.Sprintf("resolved commit %s does not match pinned %s", fullSHA, commitSHA), nil)
	}

	return &gitObjectSnapshot{
		gitBin:    gitBin,
		mirrorDir: mirror,
		commitSHA: fullSHA,
	}, nil
}

// runGitSafe executes git passing any HTTPS bearer token ONLY via GIT_CONFIG_* env vars
// (never in argv) and scrubbing the token from stderr/errors.
func runGitSafe(ctx context.Context, gitBin, dir string, token secrets.Secret, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, gitBin, args...)
	cmd.Dir = dir
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if !token.IsEmpty() {
		rawCred := "x-access-token:" + token.Value()
		hdr := "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte(rawCred))
		env = append(env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.extraheader",
			"GIT_CONFIG_VALUE_0="+hdr,
		)
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		safeErr := secrets.ScrubString(strings.TrimSpace(stderr.String()), token)
		if safeErr != "" {
			return nil, fmt.Errorf("git %s: %s (%w)", args[0], safeErr, err)
		}
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return stdout.Bytes(), nil
}

type gitObjectSnapshot struct {
	gitBin    string
	mirrorDir string
	commitSHA string
}

func (s *gitObjectSnapshot) CommitSHA() string { return s.commitSHA }

func (s *gitObjectSnapshot) ReadFile(relPath string) ([]byte, error) {
	clean, err := cleanSnapshotRelPath(relPath)
	if err != nil {
		return nil, err
	}
	out, err := runGitSafe(context.Background(), s.gitBin, s.mirrorDir, secrets.Secret{}, "show", s.commitSHA+":"+clean)
	if err != nil {
		return nil, fmt.Errorf("signer: read %s at %s: %w", clean, s.commitSHA, err)
	}
	return out, nil
}

func (s *gitObjectSnapshot) Exists(relPath string) bool {
	clean, err := cleanSnapshotRelPath(relPath)
	if err != nil {
		return false
	}
	_, err = runGitSafe(context.Background(), s.gitBin, s.mirrorDir, secrets.Secret{}, "cat-file", "-e", s.commitSHA+":"+clean)
	return err == nil
}

// DirRepoFetcher serves a local directory fixture as a pinned devinfo repository.
type DirRepoFetcher struct {
	Dir       string
	CommitSHA string
}

// FetchCommit validates the requested commitSHA (if CommitSHA is pinned on the fetcher)
// and returns a read-only directory snapshot.
func (f *DirRepoFetcher) FetchCommit(_ context.Context, commitSHA string, _ secrets.Secret) (DevinfoSnapshot, error) {
	if err := ValidateCommitSHA(commitSHA); err != nil {
		return nil, err
	}
	if f.CommitSHA != "" && !strings.EqualFold(f.CommitSHA, commitSHA) {
		return nil, wrapWireError(ErrDevinfoFetchFailed, fmt.Sprintf("requested commit %s does not match local devinfo dir commit %s", commitSHA, f.CommitSHA), nil)
	}
	return &dirSnapshot{
		root:      filepath.Clean(f.Dir),
		commitSHA: commitSHA,
	}, nil
}

type dirSnapshot struct {
	root      string
	commitSHA string
}

func (s *dirSnapshot) CommitSHA() string { return s.commitSHA }

func (s *dirSnapshot) ReadFile(relPath string) ([]byte, error) {
	clean, err := cleanSnapshotRelPath(relPath)
	if err != nil {
		return nil, err
	}
	full := filepath.Join(s.root, filepath.FromSlash(clean))
	return os.ReadFile(full)
}

func (s *dirSnapshot) Exists(relPath string) bool {
	clean, err := cleanSnapshotRelPath(relPath)
	if err != nil {
		return false
	}
	full := filepath.Join(s.root, filepath.FromSlash(clean))
	info, err := os.Stat(full)
	return err == nil && !info.IsDir()
}

// MemoryRepoFetcher is an in-memory RepoFetcher for hermetic unit and E2E tests.
// It records fetched commit SHAs (never storing raw tokens in logs).
type MemoryRepoFetcher struct {
	mu             sync.Mutex
	commits        map[string]map[string][]byte
	FetchedCommits []string
	LastTokenLen   int
	RequireToken   bool
	FetchErr       error
}

// NewMemoryRepoFetcher creates an empty in-memory RepoFetcher.
func NewMemoryRepoFetcher() *MemoryRepoFetcher {
	return &MemoryRepoFetcher{
		commits: make(map[string]map[string][]byte),
	}
}

// PutCommit registers files (slash-separated relative paths) under commitSHA.
func (m *MemoryRepoFetcher) PutCommit(commitSHA string, files map[string][]byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make(map[string][]byte, len(files))
	for k, v := range files {
		buf := make([]byte, len(v))
		copy(buf, v)
		cp[path.Clean(strings.TrimPrefix(k, "./"))] = buf
	}
	m.commits[strings.ToLower(strings.TrimSpace(commitSHA))] = cp
}

// FetchCommit returns the immutable snapshot registered for commitSHA.
func (m *MemoryRepoFetcher) FetchCommit(_ context.Context, commitSHA string, readToken secrets.Secret) (DevinfoSnapshot, error) {
	if err := ValidateCommitSHA(commitSHA); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FetchErr != nil {
		return nil, m.FetchErr
	}
	if m.RequireToken && readToken.IsEmpty() {
		return nil, wrapWireError(ErrDevinfoFetchFailed, "devinfo read token is required", nil)
	}
	m.FetchedCommits = append(m.FetchedCommits, commitSHA)
	m.LastTokenLen = readToken.Len()

	files, ok := m.commits[strings.ToLower(strings.TrimSpace(commitSHA))]
	if !ok {
		return nil, wrapWireError(ErrDevinfoFetchFailed, fmt.Sprintf("commit %s not found in fixture devinfo repo", commitSHA), nil)
	}
	return &memorySnapshot{
		commitSHA: commitSHA,
		files:     files,
	}, nil
}

type memorySnapshot struct {
	commitSHA string
	files     map[string][]byte
}

func (s *memorySnapshot) CommitSHA() string { return s.commitSHA }

func (s *memorySnapshot) ReadFile(relPath string) ([]byte, error) {
	clean, err := cleanSnapshotRelPath(relPath)
	if err != nil {
		return nil, err
	}
	b, ok := s.files[clean]
	if !ok {
		return nil, os.ErrNotExist
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp, nil
}

func (s *memorySnapshot) Exists(relPath string) bool {
	clean, err := cleanSnapshotRelPath(relPath)
	if err != nil {
		return false
	}
	_, ok := s.files[clean]
	return ok
}

func cleanSnapshotRelPath(relPath string) (string, error) {
	if strings.TrimSpace(relPath) == "" || strings.HasPrefix(relPath, "/") || strings.Contains(relPath, "\\") {
		return "", wrapWireError(ErrDevinfoPathNotAllowed, fmt.Sprintf("invalid snapshot path %q", relPath), nil)
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return "", wrapWireError(ErrDevinfoPathNotAllowed, fmt.Sprintf("invalid path segment in %q", relPath), nil)
		}
	}
	return path.Clean(relPath), nil
}
