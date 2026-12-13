package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultArchiveBranch      = "main"
	defaultArchiveAuthorName  = "Guild Hall Archive"
	defaultArchiveAuthorEmail = "archive@guildhall.local"
)

// gitArchiveEnv returns a sanitized subprocess environment for local bare Git plumbing operations
// (disabling global credential helpers and terminal prompts).
func gitArchiveEnv(extra ...string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"LC_ALL=C",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=credential.helper",
		"GIT_CONFIG_VALUE_0=",
	}
	return append(env, extra...)
}

func (s *Service) runGit(ctx context.Context, dir string, stdin []byte, extraEnv []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, s.gitBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitArchiveEnv(extraEnv...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText == "" {
			errText = strings.TrimSpace(stdout.String())
		}
		if errText != "" {
			return "", fmt.Errorf("archive: git %s: %s (%w)", args[0], errText, err)
		}
		return "", fmt.Errorf("archive: git %s: %w", args[0], err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (s *Service) runGitBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, s.gitBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitArchiveEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return nil, fmt.Errorf("archive: git %s: %s (%w)", args[0], errText, err)
		}
		return nil, fmt.Errorf("archive: git %s: %w", args[0], err)
	}
	return stdout.Bytes(), nil
}

// LocalArchiveRepoPath returns `$GH/archive/<slug>.git` for a project slug.
func (s *Service) LocalArchiveRepoPath(projectSlug string) string {
	return filepath.Join(s.archiveDir, projectSlug+".git")
}

// ensureBareArchiveRepo initializes `$GH/archive/<projectSlug>.git` as a bare Git repository on
// default branch `main` with non-fast-forward updates and ref deletions disabled (Q18 forever retention).
func (s *Service) ensureBareArchiveRepo(ctx context.Context, projectSlug string) (string, error) {
	if s.archiveDir == "" {
		return "", newError(ErrInvalidArgument, "archive directory is not configured", nil)
	}
	if err := os.MkdirAll(s.archiveDir, 0o750); err != nil {
		return "", fmt.Errorf("archive: mkdir archive root %s: %w", s.archiveDir, err)
	}

	repoPath := s.LocalArchiveRepoPath(projectSlug)
	headPath := filepath.Join(repoPath, "HEAD")
	if _, err := os.Stat(headPath); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(repoPath, 0o750); err != nil {
			return "", fmt.Errorf("archive: mkdir repo %s: %w", repoPath, err)
		}
		if _, err := s.runGit(ctx, repoPath, nil, nil, "init", "--bare", "-q", "--initial-branch="+defaultArchiveBranch); err != nil {
			// Fallback for older git versions without --initial-branch.
			if _, ferr := s.runGit(ctx, repoPath, nil, nil, "init", "--bare", "-q"); ferr != nil {
				return "", err
			}
			if _, serr := s.runGit(ctx, repoPath, nil, nil, "symbolic-ref", "HEAD", "refs/heads/"+defaultArchiveBranch); serr != nil {
				return "", serr
			}
		}
		// Harden bare archive repository against rewrites or deletions (Master Plan 16.2, Q18).
		_, _ = s.runGit(ctx, repoPath, nil, nil, "config", "receive.denyNonFastForwards", "true")
		_, _ = s.runGit(ctx, repoPath, nil, nil, "config", "receive.denyDeletes", "true")
	} else if err != nil {
		return "", fmt.Errorf("archive: stat repo %s: %w", repoPath, err)
	}
	return repoPath, nil
}

// repoHeadCommit returns the current commit SHA of refs/heads/main (or "" if the repo has no commits yet).
func (s *Service) repoHeadCommit(ctx context.Context, repoPath string) (string, error) {
	if _, err := os.Stat(filepath.Join(repoPath, "HEAD")); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	sha, err := s.runGit(ctx, repoPath, nil, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+defaultArchiveBranch)
	if err != nil {
		// Unborn branch has no commit yet.
		return "", nil
	}
	return strings.TrimSpace(sha), nil
}

// commitFilesToBareRepo writes files into the bare archive repository on `refs/heads/main`
// strictly as an append-only fast-forward commit using pure Git plumbing (no working tree,
// no os.RemoveAll), preserving every prior stage and snapshot in the tree, and attaches an
// immutable tag `refs/tags/<tagName>` when tagName is non-empty.
func (s *Service) commitFilesToBareRepo(
	ctx context.Context,
	repoPath string,
	files map[string][]byte,
	commitMsg string,
	tagName string,
	at time.Time,
) (string, error) {
	if len(files) == 0 {
		return "", newError(ErrInvalidArgument, "cannot commit empty archive file set", nil)
	}

	parentSHA, err := s.repoHeadCommit(ctx, repoPath)
	if err != nil {
		return "", err
	}

	// Create a single ephemeral index file (never a directory; removed with os.Remove).
	tmpIdxFile, err := os.CreateTemp(repoPath, "tmp-index-*")
	if err != nil {
		return "", fmt.Errorf("archive: create temp git index: %w", err)
	}
	tmpIdxPath := tmpIdxFile.Name()
	_ = tmpIdxFile.Close()
	// Remove the empty file first so git creates a fresh index binary format.
	_ = os.Remove(tmpIdxPath)
	defer func() {
		_ = os.Remove(tmpIdxPath)
	}()

	idxEnv := []string{
		"GIT_DIR=" + repoPath,
		"GIT_INDEX_FILE=" + tmpIdxPath,
	}

	// Preserve every file from previous stage archives on main (append-only forever history).
	if parentSHA != "" {
		if _, err := s.runGit(ctx, repoPath, nil, idxEnv, "read-tree", parentSHA); err != nil {
			return "", fmt.Errorf("archive: read-tree parent %s: %w", parentSHA, err)
		}
	}

	// Sort paths deterministically and hash each file directly into the bare object database.
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var indexBuf bytes.Buffer
	for _, p := range paths {
		cleanPath := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(p)), "/")
		if cleanPath == "" || cleanPath == "." || strings.HasPrefix(cleanPath, "..") {
			return "", newError(ErrInvalidArgument, fmt.Sprintf("invalid archive repo path %q", p), nil)
		}
		blobOID, err := s.runGit(ctx, repoPath, files[p], idxEnv, "hash-object", "-w", "--stdin")
		if err != nil {
			return "", fmt.Errorf("archive: hash-object %s: %w", cleanPath, err)
		}
		fmt.Fprintf(&indexBuf, "100644 blob %s\t%s\n", strings.TrimSpace(blobOID), cleanPath)
	}

	if _, err := s.runGit(ctx, repoPath, indexBuf.Bytes(), idxEnv, "update-index", "--index-info"); err != nil {
		return "", fmt.Errorf("archive: update-index: %w", err)
	}

	treeOID, err := s.runGit(ctx, repoPath, nil, idxEnv, "write-tree")
	if err != nil {
		return "", fmt.Errorf("archive: write-tree: %w", err)
	}

	ts := strconv.FormatInt(at.UTC().Unix(), 10) + " +0000"
	commitEnv := append(idxEnv,
		"GIT_AUTHOR_NAME="+defaultArchiveAuthorName,
		"GIT_AUTHOR_EMAIL="+defaultArchiveAuthorEmail,
		"GIT_AUTHOR_DATE="+ts,
		"GIT_COMMITTER_NAME="+defaultArchiveAuthorName,
		"GIT_COMMITTER_EMAIL="+defaultArchiveAuthorEmail,
		"GIT_COMMITTER_DATE="+ts,
	)

	commitArgs := []string{"commit-tree", strings.TrimSpace(treeOID)}
	if parentSHA != "" {
		commitArgs = append(commitArgs, "-p", parentSHA)
	}
	commitSHA, err := s.runGit(ctx, repoPath, []byte(commitMsg+"\n"), commitEnv, commitArgs...)
	if err != nil {
		return "", fmt.Errorf("archive: commit-tree: %w", err)
	}
	commitSHA = strings.TrimSpace(commitSHA)

	// Compare-and-swap ref advance on refs/heads/main (strictly fast-forward, never forced).
	oldArg := "0000000000000000000000000000000000000000"
	if parentSHA != "" {
		oldArg = parentSHA
	}
	if _, err := s.runGit(ctx, repoPath, nil, idxEnv, "update-ref", "refs/heads/"+defaultArchiveBranch, commitSHA, oldArg); err != nil {
		return "", fmt.Errorf("archive: update-ref main: %w", err)
	}

	// Ensure HEAD points to refs/heads/main so `git rev-parse HEAD` resolves cleanly for archive/remote.
	_, _ = s.runGit(ctx, repoPath, nil, idxEnv, "symbolic-ref", "HEAD", "refs/heads/"+defaultArchiveBranch)

	// Create an immutable tag for this closed-stage snapshot (zero old OID refuses overwriting any existing tag).
	if trimmedTag := strings.TrimSpace(tagName); trimmedTag != "" {
		if _, err := s.runGit(ctx, repoPath, nil, idxEnv,
			"update-ref", "refs/tags/"+trimmedTag, commitSHA, "0000000000000000000000000000000000000000",
		); err != nil {
			return "", fmt.Errorf("archive: create immutable tag %s: %w", trimmedTag, err)
		}
	}

	return commitSHA, nil
}

// readBareRepoFile reads filePath at rev from bare repoPath via `git show`.
func (s *Service) readBareRepoFile(ctx context.Context, repoPath, rev, filePath string) ([]byte, error) {
	if strings.TrimSpace(rev) == "" {
		rev = "HEAD"
	}
	return s.runGitBytes(ctx, repoPath, "show", rev+":"+filePath)
}
