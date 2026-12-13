package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
)

// maxUntrackedTotalBytes matches Dev Plan §4.4 step 3 & Master Plan C14 (`shim.untracked_max_mb = 20`).
const maxUntrackedTotalBytes = 20 << 20

type sourceCapture struct {
	RepoPath  string
	WorkDir   string
	SrcCommit string
	Branch    string
	CwdRel    string
	Patch     []byte
	Untracked []buildq.UntrackedFile
	Skipped   []string
}

// captureSource inspects cwd: if inside a git repository with a valid HEAD commit, it captures
// HEAD, current branch, `git diff --binary HEAD`, and untracked files up to 20 MiB total
// (Dev Plan §4.4 step 3). Otherwise it falls back to direct WorkDir mode.
func captureSource(ctx context.Context, cwd string) sourceCapture {
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		absCwd = cwd
	}
	top, ok := gitOutput(ctx, absCwd, "rev-parse", "--show-toplevel")
	if !ok || top == "" {
		return sourceCapture{WorkDir: absCwd}
	}
	head, ok := gitOutput(ctx, top, "rev-parse", "--verify", "HEAD")
	if !ok || head == "" {
		return sourceCapture{WorkDir: absCwd}
	}
	branch, _ := gitOutput(ctx, top, "symbolic-ref", "--short", "HEAD")

	// Resolve symlinks on both paths so filepath.Rel works cleanly on macOS (/var -> /private/var).
	topEval := top
	if e, err := filepath.EvalSymlinks(top); err == nil {
		topEval = e
	}
	cwdEval := absCwd
	if e, err := filepath.EvalSymlinks(absCwd); err == nil {
		cwdEval = e
	}
	cwdRel := ""
	if rel, err := filepath.Rel(topEval, cwdEval); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		cwdRel = filepath.ToSlash(rel)
	}

	// Capture tracked uncommitted changes as binary diff.
	diffCmd := exec.CommandContext(ctx, "git", "-C", topEval, "diff", "--binary", "HEAD")
	patchBytes, _ := diffCmd.Output()

	// Capture untracked files under 20 MiB total.
	var untracked []buildq.UntrackedFile
	var skipped []string
	lsCmd := exec.CommandContext(ctx, "git", "-C", topEval, "ls-files", "--others", "--exclude-standard", "-z")
	if rawList, err := lsCmd.Output(); err == nil && len(rawList) > 0 {
		var totalBytes int64
		for _, item := range bytes.Split(rawList, []byte{0}) {
			if len(item) == 0 {
				continue
			}
			relPath := filepath.ToSlash(string(item))
			fullPath := filepath.Join(topEval, filepath.FromSlash(relPath))
			info, serr := os.Lstat(fullPath)
			if serr != nil || !info.Mode().IsRegular() {
				continue
			}
			if totalBytes+info.Size() > maxUntrackedTotalBytes {
				skipped = append(skipped, relPath)
				continue
			}
			data, rerr := os.ReadFile(fullPath)
			if rerr != nil {
				continue
			}
			totalBytes += int64(len(data))
			untracked = append(untracked, buildq.UntrackedFile{
				Path: relPath,
				Mode: uint32(info.Mode().Perm()),
				Data: data,
			})
		}
	}

	return sourceCapture{
		RepoPath:  topEval,
		SrcCommit: head,
		Branch:    branch,
		CwdRel:    cwdRel,
		Patch:     patchBytes,
		Untracked: untracked,
		Skipped:   skipped,
	}
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, bool) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}
