package git_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/git"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// TestAcceptance1_ExecutorCommitCarriesAllFiveMasterPlan92Trailers verifies WP-107 Acceptance 1:
// a real `git commit` inside a Guild Hall worktree carries ALL FIVE exact Master Plan 9.2
// trailer lines, initiator as Author, and Guild Hall Hub as Committer, plus private-thread redaction.
func TestAcceptance1_ExecutorCommitCarriesAllFiveMasterPlan92Trailers(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, limits.For(limits.Lean, limits.DiskSmall), nil)
	remote, _ := initBareRemote(t, nil)

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_site",
		ProjectID:    "prj_site",
		ProjectSlug:  "site",
		RemoteURL:    remote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}

	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01J9SITEFIXES",
		ProjectID:    "prj_site",
		ProjectSlug:  "site",
		ThreadSlug:   "site-fixes",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}

	tc := git.TurnCommitContext{
		TurnID:                "trn_01JATEST0001",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "site-fixes",
		Private:               false,
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_7f3a1234",
		Cosenders: []git.CoSender{
			{MemberID: "mem_leo", Name: "Leo Wang", Email: "leo@example.com"},
		},
		Backend:      "hermes",
		Role:         "coder",
		Model:        "claude-sonnet-4-6",
		FencingToken: 1,
	}
	handle, err := env.svc.BeginTurnCommitContext(ctx, tc)
	if err != nil {
		t.Fatalf("BeginTurnCommitContext: %v", err)
	}

	// Verify hook context files are mode 0600 inside mode 0700 turn directory.
	for _, p := range []string{handle.ContextPath, handle.TrailersPath, filepath.Join(env.hubRoot, "run", "hooks.key")} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("expected mode 0600 for %s, got %o", p, perm)
		}
	}

	writeWorktreeFile(t, wt.Path, "index.html", "<h1>Fixed</h1>\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "index.html")
	mustRunGit(t, wt.Path, handle.Env(), "commit", "-m", "fix: repair header alignment")

	// Inspect author, committer, full commit body, and git-parsed %(trailers).
	ident := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "log", "-1", "--format=%an|%ae|%cn|%ce"))
	wantIdent := "Mia Zhang|mia@example.com|Guild Hall Hub|hub@guildhall.invalid"
	if ident != wantIdent {
		t.Fatalf("commit identity = %q, want %q", ident, wantIdent)
	}

	rawTrailers := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "log", "-1", "--format=%(trailers)"))
	wantLines := []string{
		"Co-authored-by: Leo Wang <leo@example.com>",
		"Guild-Hall-Initiated-By: mia@example.com (feishu:ou_7f3a1234)",
		"Guild-Hall-Thread: site-fixes (thr_01J9SITEFIXES)",
		"Guild-Hall-Turn: trn_01JATEST0001",
		"Guild-Hall-Backend: hermes/coder model=claude-sonnet-4-6",
	}
	gotLines := strings.Split(rawTrailers, "\n")
	if len(gotLines) != len(wantLines) {
		t.Fatalf("got %d trailers:\n%s\nwant %d trailers:\n%s",
			len(gotLines), rawTrailers, len(wantLines), strings.Join(wantLines, "\n"))
	}
	for i := range wantLines {
		if gotLines[i] != wantLines[i] {
			t.Errorf("trailer[%d] = %q, want %q", i, gotLines[i], wantLines[i])
		}
	}

	// Verify Go-side VerifyCommitMessageTrailers agrees with the hook.
	fullMsg := mustRunGit(t, wt.Path, nil, "log", "-1", "--format=%B")
	if err := git.VerifyCommitMessageTrailers(fullMsg, tc); err != nil {
		t.Fatalf("VerifyCommitMessageTrailers rejected valid commit: %v", err)
	}

	// Verify same-turn amend (--no-edit) is idempotent and does not duplicate trailers.
	writeWorktreeFile(t, wt.Path, "index.html", "<h1>Fixed v2</h1>\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "index.html")
	mustRunGit(t, wt.Path, handle.Env(), "commit", "--amend", "--no-edit")
	amendedTrailers := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "log", "-1", "--format=%(trailers)"))
	if amendedTrailers != strings.Join(wantLines, "\n") {
		t.Fatalf("amended trailers mismatch:\ngot:\n%s\nwant:\n%s", amendedTrailers, strings.Join(wantLines, "\n"))
	}

	// Verify commits with existing non-Guild-Hall trailers merge cleanly into one trailer block.
	writeWorktreeFile(t, wt.Path, "extra.txt", "hello\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "extra.txt")
	mustRunGit(t, wt.Path, handle.Env(), "commit", "-m", "fix: add note\n\nFixes: #42")
	withExtra := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "log", "-1", "--format=%(trailers)"))
	if !strings.HasPrefix(withExtra, "Fixes: #42\n"+strings.Join(wantLines, "\n")) {
		t.Fatalf("expected existing Fixes trailer + 5 Guild Hall trailers in one block, got:\n%s", withExtra)
	}

	// Verify fallback lookup via active-worktrees.tsv when GUILDHALL_TURN_ID is absent from env.
	noTurnEnv := map[string]string{
		"GIT_AUTHOR_NAME":     "Mia Zhang",
		"GIT_AUTHOR_EMAIL":    "mia@example.com",
		"GIT_COMMITTER_NAME":  git.CommitterName,
		"GIT_COMMITTER_EMAIL": git.CommitterEmail,
	}
	writeWorktreeFile(t, wt.Path, "fallback.txt", "ok\n")
	mustRunGit(t, wt.Path, noTurnEnv, "add", "fallback.txt")
	mustRunGit(t, wt.Path, noTurnEnv, "commit", "-m", "chore: commit without env turn id")
	fallbackTrailers := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "log", "-1", "--format=%(trailers)"))
	if fallbackTrailers != strings.Join(wantLines, "\n") {
		t.Fatalf("fallback lookup trailers mismatch:\ngot:\n%s", fallbackTrailers)
	}

	// Verify private thread never leaks its title/slug (Master Plan 9.2: "private (thr_...)").
	wtPriv, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01J9PRIVATE",
		ProjectID:    "prj_site",
		ProjectSlug:  "site",
		ThreadSlug:   "top-secret-payroll-title",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree private: %v", err)
	}
	privCtx := git.TurnCommitContext{
		TurnID:                "trn_01JAPRIV0001",
		ThreadID:              wtPriv.ThreadID,
		ThreadSlug:            "top-secret-payroll-title",
		Private:               true,
		RepositoryID:          repo.ID,
		Branch:                wtPriv.Branch,
		WorktreePath:          wtPriv.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_7f3a1234",
		Backend:               "claudecode",
		Model:                 "claude-opus-4-6",
		FencingToken:          1,
	}
	privHandle, err := env.svc.BeginTurnCommitContext(ctx, privCtx)
	if err != nil {
		t.Fatalf("BeginTurnCommitContext private: %v", err)
	}
	writeWorktreeFile(t, wtPriv.Path, "notes.txt", "private work\n")
	mustRunGit(t, wtPriv.Path, privHandle.Env(), "add", "notes.txt")
	mustRunGit(t, wtPriv.Path, privHandle.Env(), "commit", "-m", "feat: private work")

	privMsg := mustRunGit(t, wtPriv.Path, nil, "log", "-1", "--format=%B")
	if strings.Contains(privMsg, "top-secret-payroll-title") {
		t.Fatalf("private thread slug leaked into commit message:\n%s", privMsg)
	}
	if !strings.Contains(privMsg, "Guild-Hall-Thread: private (thr_01J9PRIVATE)") {
		t.Fatalf("missing private thread trailer:\n%s", privMsg)
	}
	if strings.Contains(privMsg, "Co-authored-by:") {
		t.Fatalf("unexpected Co-authored-by trailer when no co-senders exist:\n%s", privMsg)
	}
}

// TestAcceptance2_ForgedOrAlteredTrailerRejectedByCommitMsg verifies WP-107 Acceptance 2:
// any commit carrying forged, altered, missing, misplaced, or HMAC-tampered trailers is REJECTED
// by the commit-msg hook (non-zero exit, commit aborted).
func TestAcceptance2_ForgedOrAlteredTrailerRejectedByCommitMsg(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, limits.For(limits.Lean, limits.DiskSmall), nil)
	remote, _ := initBareRemote(t, nil)

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_forge",
		ProjectID:    "prj_forge",
		ProjectSlug:  "forge",
		RemoteURL:    remote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01J9FORGE",
		ProjectID:    "prj_forge",
		ProjectSlug:  "forge",
		ThreadSlug:   "forge-test",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}

	tc := git.TurnCommitContext{
		TurnID:                "trn_01JAFORGE01",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "forge-test",
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_7f3a1234",
		Cosenders: []git.CoSender{
			{MemberID: "mem_leo", Name: "Leo Wang", Email: "leo@example.com"},
		},
		Backend:      "hermes",
		Role:         "coder",
		Model:        "claude-sonnet-4-6",
		FencingToken: 1,
	}
	handle, err := env.svc.BeginTurnCommitContext(ctx, tc)
	if err != nil {
		t.Fatalf("BeginTurnCommitContext: %v", err)
	}

	beforeHEAD := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "rev-parse", "HEAD"))
	writeWorktreeFile(t, wt.Path, "a.txt", "change 1\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "a.txt")

	assertRejected := func(t *testing.T, name string, extraEnv map[string]string, commitArgs ...string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			runEnv := handle.Env()
			for k, v := range extraEnv {
				runEnv[k] = v
			}
			args := append([]string{"commit"}, commitArgs...)
			out, errOut, err := runGitCmd(wt.Path, runEnv, args...)
			if err == nil {
				t.Fatalf("expected commit to be REJECTED, but succeeded!\nstdout: %s\nstderr: %s", out, errOut)
			}
			afterHEAD := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "rev-parse", "HEAD"))
			if afterHEAD != beforeHEAD {
				t.Fatalf("HEAD moved on rejected commit: %s -> %s", beforeHEAD, afterHEAD)
			}
			if !strings.Contains(errOut, "guildhall") {
				t.Errorf("expected guildhall rejection message in stderr, got: %q", errOut)
			}
		})
	}

	// 1. Forged initiator trailer supplied in -m.
	assertRejected(t, "forged_initiator_in_dash_m", nil,
		"-m", "feat: spoof\n\nGuild-Hall-Initiated-By: eve@evil.com (feishu:ou_evil)")

	// 2. Forged turn ID mutated after prepare-commit-msg via GIT_EDITOR.
	tamperTurnEditor := writeEditorScript(t, `sed 's/trn_01JAFORGE01/trn_01JAFAKE999/' "$1" > "$1.tmp" && mv "$1.tmp" "$1"`)
	assertRejected(t, "altered_turn_via_editor", map[string]string{"GIT_EDITOR": tamperTurnEditor},
		"-m", "feat: tamper turn", "--edit")

	// 3. Altered backend/model via GIT_EDITOR.
	tamperBackendEditor := writeEditorScript(t, `sed 's/claude-sonnet-4-6/evil-model/' "$1" > "$1.tmp" && mv "$1.tmp" "$1"`)
	assertRejected(t, "altered_backend_via_editor", map[string]string{"GIT_EDITOR": tamperBackendEditor},
		"-m", "feat: tamper backend", "--edit")

	// 4. Stripped Guild-Hall-Thread trailer via GIT_EDITOR.
	dropThreadEditor := writeEditorScript(t, `grep -v '^Guild-Hall-Thread:' "$1" > "$1.tmp" && mv "$1.tmp" "$1"`)
	assertRejected(t, "missing_thread_trailer_via_editor", map[string]string{"GIT_EDITOR": dropThreadEditor},
		"-m", "feat: drop thread", "--edit")

	// 5. Injected extra forged Co-authored-by via GIT_EDITOR.
	extraCoAuthorEditor := writeEditorScript(t, `printf '\nCo-authored-by: Fake User <fake@evil.com>\n' >> "$1"`)
	assertRejected(t, "forged_extra_coauthor_via_editor", map[string]string{"GIT_EDITOR": extraCoAuthorEditor},
		"-m", "feat: add fake coauthor", "--edit")

	// 6. Smuggled forged trailer in body paragraph above valid trailer block.
	smuggleBodyEditor := writeEditorScript(t, `
		{
			printf 'feat: smuggle\n\nGuild-Hall-Initiated-By: eve@evil.com (feishu:ou_evil)\n\n'
			cat "$1" | tail -n +3
		} > "$1.tmp" && mv "$1.tmp" "$1"
	`)
	assertRejected(t, "smuggled_body_trailer_via_editor", map[string]string{"GIT_EDITOR": smuggleBodyEditor},
		"-m", "feat: smuggle", "--edit")

	// 7. Cross-worktree turn ID replay rejected.
	wt2, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01J9OTHER",
		ProjectID:    "prj_forge",
		ProjectSlug:  "forge",
		ThreadSlug:   "other-thread",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree wt2: %v", err)
	}
	writeWorktreeFile(t, wt2.Path, "b.txt", "cross\n")
	mustRunGit(t, wt2.Path, handle.Env(), "add", "b.txt")
	if _, errOut, err := runGitCmd(wt2.Path, handle.Env(), "commit", "-m", "feat: cross-worktree replay"); err == nil {
		t.Fatalf("expected cross-worktree turn replay to fail, but succeeded")
	} else if !strings.Contains(errOut, "not bound to worktree") {
		t.Errorf("expected worktree binding error, got: %s", errOut)
	}

	// 8. Tampered commit-trailers file on disk detected by HMAC check.
	origTrailers, err := os.ReadFile(handle.TrailersPath)
	if err != nil {
		t.Fatalf("read commit-trailers: %v", err)
	}
	tampered := strings.ReplaceAll(string(origTrailers), "mia@example.com", "hacker@evil.com")
	if err := os.WriteFile(handle.TrailersPath, []byte(tampered), 0o600); err != nil {
		t.Fatalf("tamper commit-trailers: %v", err)
	}
	assertRejected(t, "tampered_turn_trailers_hmac", nil, "-m", "feat: tampered disk file")
	// Restore file so EndTurnCommitContext cleans cleanly.
	if err := os.WriteFile(handle.TrailersPath, origTrailers, 0o600); err != nil {
		t.Fatalf("restore commit-trailers: %v", err)
	}

	// 9. Commit attempted with no active turn context (after EndTurnCommitContext) is rejected.
	if err := env.svc.EndTurnCommitContext(ctx, tc.TurnID); err != nil {
		t.Fatalf("EndTurnCommitContext: %v", err)
	}
	assertRejected(t, "no_active_turn_context", map[string]string{"GUILDHALL_TURN_ID": ""}, "-m", "feat: after turn end")
}

// TestAcceptance3_DirectGitPushFailsWithPushThroughGuildHall verifies WP-107 Acceptance 3:
// running `git push` directly from a Guild Hall worktree ALWAYS fails with "push through Guild Hall".
func TestAcceptance3_DirectGitPushFailsWithPushThroughGuildHall(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, limits.For(limits.Lean, limits.DiskSmall), nil)
	remote, _ := initBareRemote(t, nil)

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_pushblock",
		ProjectID:    "prj_pushblock",
		ProjectSlug:  "pushblock",
		RemoteURL:    remote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01J9PUSH",
		ProjectID:    "prj_pushblock",
		ProjectSlug:  "pushblock",
		ThreadSlug:   "blocked-push",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}

	handle, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01JAPUSH01",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "blocked-push",
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_7f3a1234",
		Backend:               "hermes/coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          1,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext: %v", err)
	}

	writeWorktreeFile(t, wt.Path, "push.txt", "do not push directly\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "push.txt")
	mustRunGit(t, wt.Path, handle.Env(), "commit", "-m", "feat: commit before blocked push")

	out, errOut, err := runGitCmd(wt.Path, handle.Env(), "push", "origin", "HEAD")
	if err == nil {
		t.Fatalf("expected direct git push to fail, but succeeded!\nstdout: %s\nstderr: %s", out, errOut)
	}
	if !strings.Contains(errOut, "push through Guild Hall") {
		t.Fatalf("expected stderr to contain %q, got:\n%s", "push through Guild Hall", errOut)
	}

	// Confirm the upstream remote never received the branch.
	remoteRefs := mustRunGit(t, remote, nil, "for-each-ref", "refs/heads/")
	if strings.Contains(remoteRefs, wt.Branch) {
		t.Fatalf("branch %s unexpectedly reached remote:\n%s", wt.Branch, remoteRefs)
	}
}

func writeEditorScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "editor.sh")
	script := "#!/bin/sh\nset -eu\n" + body + "\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write editor script: %v", err)
	}
	return p
}
