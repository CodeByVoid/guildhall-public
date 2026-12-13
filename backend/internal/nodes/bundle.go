package nodes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// BundleArtifact describes a generated git bundle ready for transfer over /node/v1/jobs/{job}/bundle.
type BundleArtifact struct {
	Path        string
	SHA256      string
	SizeBytes   int64
	CommitSHA   string
	RefName     string
	BareRepo    string
	BasesUsed   []string
	Incremental bool
}

// CreateBundle packages `commitSHA` from bare git repository `bareRepoPath` into `outPath` using
// `git bundle create` (Dev Plan §20.7, R26). If `cachedBases` contains ancestor commits already held
// by the node, an incremental bundle is created; otherwise a full bundle is produced.
// Enforces the 2 GiB (or custom maxBytes) cap with ErrBundleTooLarge.
func CreateBundle(
	ctx context.Context,
	bareRepoPath string,
	jobID string,
	commitSHA string,
	cachedBases []string,
	outPath string,
	maxBytes int64,
) (*BundleArtifact, error) {
	bareRepoPath = strings.TrimSpace(bareRepoPath)
	jobID = strings.TrimSpace(jobID)
	commitSHA = strings.TrimSpace(commitSHA)
	if bareRepoPath == "" {
		return nil, invalidArg("bare repository path is required for git bundle")
	}
	if jobID == "" {
		return nil, invalidArg("job_id is required for git bundle")
	}
	if commitSHA == "" {
		return nil, invalidArg("commit SHA is required for git bundle")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBundleBytes
	}

	resolvedSHA, err := runGit(ctx, bareRepoPath, "rev-parse", "--verify", commitSHA+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("nodes: resolve commit %q: %w", commitSHA, err)
	}
	resolvedSHA = strings.TrimSpace(resolvedSHA)

	refName := jobBundleRef(jobID)
	if _, err := runGit(ctx, bareRepoPath, "update-ref", refName, resolvedSHA); err != nil {
		return nil, fmt.Errorf("nodes: update bundle ref %s: %w", refName, err)
	}

	cleanupRefOnErr := true
	defer func() {
		if cleanupRefOnErr {
			_, _ = runGit(context.Background(), bareRepoPath, "update-ref", "-d", refName)
		}
	}()

	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		return nil, fmt.Errorf("nodes: create bundle directory: %w", err)
	}
	// Remove any stale file at outPath before recreating.
	_ = os.Remove(outPath)

	// Select valid strict ancestor bases reported by the node's CachedRepo frames (§20.7).
	bases := make([]string, 0, len(cachedBases))
	seenBase := make(map[string]struct{}, len(cachedBases))
	for _, rawBase := range cachedBases {
		b := strings.TrimSpace(rawBase)
		if b == "" {
			continue
		}
		baseSHA, berr := runGit(ctx, bareRepoPath, "rev-parse", "--verify", b+"^{commit}")
		if berr != nil {
			continue
		}
		baseSHA = strings.TrimSpace(baseSHA)
		// Never exclude the target commit itself; git refuses empty bundles.
		if baseSHA == resolvedSHA {
			continue
		}
		if _, dup := seenBase[baseSHA]; dup {
			continue
		}
		if _, aerr := runGit(ctx, bareRepoPath, "merge-base", "--is-ancestor", baseSHA, resolvedSHA); aerr == nil {
			seenBase[baseSHA] = struct{}{}
			bases = append(bases, baseSHA)
		}
	}

	incremental := false
	if len(bases) > 0 {
		args := make([]string, 0, 4+len(bases))
		args = append(args, "bundle", "create", outPath, refName)
		for _, b := range bases {
			args = append(args, "^"+b)
		}
		if _, err := runGit(ctx, bareRepoPath, args...); err == nil {
			incremental = true
		} else {
			// Fallback to full bundle if bases produced an empty range or unbundleable edge case.
			_ = os.Remove(outPath)
			bases = nil
		}
	}

	if !incremental {
		if _, err := runGit(ctx, bareRepoPath, "bundle", "create", outPath, refName); err != nil {
			_ = os.Remove(outPath)
			return nil, fmt.Errorf("nodes: git bundle create: %w", err)
		}
	}

	info, err := os.Stat(outPath)
	if err != nil {
		_ = os.Remove(outPath)
		return nil, fmt.Errorf("nodes: stat bundle: %w", err)
	}
	if info.Size() > maxBytes {
		_ = os.Remove(outPath)
		return nil, wrapWire(ErrBundleTooLarge,
			fmt.Sprintf("git bundle size %d exceeds %d byte limit", info.Size(), maxBytes), nil)
	}

	digest, err := hashFileSHA256(outPath)
	if err != nil {
		_ = os.Remove(outPath)
		return nil, fmt.Errorf("nodes: hash bundle: %w", err)
	}

	cleanupRefOnErr = false
	return &BundleArtifact{
		Path:        outPath,
		SHA256:      digest,
		SizeBytes:   info.Size(),
		CommitSHA:   resolvedSHA,
		RefName:     refName,
		BareRepo:    bareRepoPath,
		BasesUsed:   bases,
		Incremental: incremental,
	}, nil
}

// CleanupBundle deletes the single temporary bundle file and removes refs/guildhall/jobs/<job>.
// Uses os.Remove on the single file (never os.RemoveAll, per AGENTS.md §3).
func CleanupBundle(ctx context.Context, art *BundleArtifact) {
	if art == nil {
		return
	}
	if art.Path != "" {
		_ = os.Remove(art.Path)
	}
	if art.BareRepo != "" && art.RefName != "" {
		_, _ = runGit(ctx, art.BareRepo, "update-ref", "-d", art.RefName)
	}
}

func jobBundleRef(jobID string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, jobID)
	return "refs/guildhall/jobs/" + safe
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s: %w", strings.Join(args, " "), msg, err)
	}
	return stdout.String(), nil
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	buf := make([]byte, 256*1024)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SanitizeArtifactName validates an uploaded artifact filename, preventing path traversal.
func SanitizeArtifactName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(trimmed) > 255 {
		return "", errors.New("artifact name must be 1..255 characters")
	}
	if strings.Contains(trimmed, "/") || strings.Contains(trimmed, `\`) || strings.Contains(trimmed, "..") {
		return "", errors.New("artifact name must not contain path separators or traversal")
	}
	if trimmed == "." || trimmed == ".." {
		return "", errors.New("artifact name invalid")
	}
	return trimmed, nil
}
