package git_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/git"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func TestCommitRecordViaPostCommitHookAndVerifyBeforePush(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, limits.For(limits.Lean, limits.DiskSmall), nil)
	srv := httptest.NewServer(env.svc.InternalHandler())
	t.Cleanup(srv.Close)
	env.svc.SetInternalURL(srv.URL)

	remote, _ := initBareRemote(t, nil)
	seedMemberAndThread(t, env.store, "prj_app", "thr_01J9APP", "shared", "mem_mia", "ou_mia_01", "Mia Zhang", "mia@example.com")
	seedMemberAndThread(t, env.store, "prj_app", "", "shared", "mem_leo", "ou_leo_02", "Leo Wang", "leo@example.com")

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_app",
		ProjectID:    "prj_app",
		ProjectSlug:  "app",
		RemoteURL:    remote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01J9APP",
		ProjectID:    "prj_app",
		ProjectSlug:  "app",
		ThreadSlug:   "checkout-flow",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}

	// Acquire a real branch lock with fencing token.
	lockRes := locks.BranchResource(repo.ID, wt.Branch)
	fencingTok, err := env.locks.Acquire(ctx, lockRes, locks.Holder{TurnID: "trn_01JAAPP01", PID: 12345})
	if err != nil {
		t.Fatalf("locks.Acquire: %v", err)
	}

	handle, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01JAAPP01",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "checkout-flow",
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_mia_01",
		Cosenders: []git.CoSender{
			{MemberID: "mem_leo", Name: "Leo Wang", Email: "leo@example.com"},
		},
		Backend:      "hermes",
		Role:         "coder",
		Model:        "claude-sonnet-4-6",
		FencingToken: fencingTok,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext: %v", err)
	}

	// Make 2 real commits; post-commit hook calls /internal/git/v1/RecordCommit automatically.
	writeWorktreeFile(t, wt.Path, "cart.go", "package cart\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "cart.go")
	mustRunGit(t, wt.Path, handle.Env(), "commit", "-m", "feat: add cart")
	sha1 := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "rev-parse", "HEAD"))

	writeWorktreeFile(t, wt.Path, "pay.go", "package cart\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "pay.go")
	mustRunGit(t, wt.Path, handle.Env(), "commit", "-m", "feat: add payment")
	sha2 := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "rev-parse", "HEAD"))

	// Both commits must now be persisted in SQLite commit_record via post-commit hook!
	recs, err := env.svc.ListCommitRecords(ctx, repo.ID, wt.ThreadID)
	if err != nil {
		t.Fatalf("ListCommitRecords: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("expected 2 commit_record rows from post-commit hook, got %d", len(recs))
	}
	if recs[0].SHA != sha1 || recs[1].SHA != sha2 {
		t.Fatalf("recorded SHAs = [%s, %s], want [%s, %s]", recs[0].SHA, recs[1].SHA, sha1, sha2)
	}
	if recs[0].InitiatorID != "mem_mia" || len(recs[0].CosenderIDs) != 1 || recs[0].CosenderIDs[0] != "mem_leo" {
		t.Fatalf("unexpected attribution in commit_record: %+v", recs[0])
	}
	if recs[0].FencingToken != fencingTok {
		t.Fatalf("fencing_token = %d, want %d", recs[0].FencingToken, fencingTok)
	}

	// Verify audit event git.commit_recorded was emitted twice.
	audEvents := env.audSink.Events()
	if len(audEvents) != 2 || audEvents[0].Action != "git.commit_recorded" {
		t.Fatalf("expected 2 git.commit_recorded audit events, got %+v", audEvents)
	}

	// VerifyBeforePush succeeds with valid fencing token and recorded commits.
	res, err := env.svc.VerifyBeforePush(ctx, git.VerifyPushRequest{
		RepositoryID: repo.ID,
		ThreadID:     wt.ThreadID,
		Branch:       wt.Branch,
		FencingToken: fencingTok,
	})
	if err != nil {
		t.Fatalf("VerifyBeforePush: %v", err)
	}
	if len(res.RangeSHAs) != 2 || len(res.Records) != 2 {
		t.Fatalf("expected 2 verified commits, got range=%v records=%d", res.RangeSHAs, len(res.Records))
	}

	// MarkCommitsPushed sets pushed_at cleanly.
	pushedAt := time.Now().UTC().Truncate(time.Millisecond)
	if err := env.svc.MarkCommitsPushed(ctx, []string{sha1, sha2}, pushedAt); err != nil {
		t.Fatalf("MarkCommitsPushed: %v", err)
	}
	rec1, err := env.svc.GetCommitRecord(ctx, sha1)
	if err != nil {
		t.Fatalf("GetCommitRecord: %v", err)
	}
	if rec1.PushedAt == nil || *rec1.PushedAt != pushedAt.UnixMilli() {
		t.Fatalf("pushed_at = %v, want %d", rec1.PushedAt, pushedAt.UnixMilli())
	}

	// Verify HTTP endpoint rejects unauthenticated or invalid-token calls.
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/internal/git/v1/RecordCommit",
		bytes.NewBufferString(`{"sha":"`+sha1+`","turn_id":"trn_01JAAPP01"}`))
	httpReq.Header.Set("Authorization", "Bearer bogus-token")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("http post: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on bad turn token, got %d", resp.StatusCode)
	}
}

func TestVerifyBeforePushFailsOnStaleFencingTokenAndUnrecordedCommit(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, limits.For(limits.Lean, limits.DiskSmall), nil)
	remote, _ := initBareRemote(t, nil)
	seedMemberAndThread(t, env.store, "prj_sec", "thr_01J9SEC", "shared", "mem_mia", "ou_mia", "Mia Zhang", "mia@example.com")

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_sec",
		ProjectID:    "prj_sec",
		ProjectSlug:  "sec",
		RemoteURL:    remote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}
	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01J9SEC",
		ProjectID:    "prj_sec",
		ProjectSlug:  "sec",
		ThreadSlug:   "sec-gate",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}

	lockRes := locks.BranchResource(repo.ID, wt.Branch)
	tok1, err := env.locks.Acquire(ctx, lockRes, locks.Holder{TurnID: "trn_01JASEC1"})
	if err != nil {
		t.Fatalf("Acquire tok1: %v", err)
	}

	tc := git.TurnCommitContext{
		TurnID:                "trn_01JASEC1",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "sec-gate",
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_mia",
		Backend:               "hermes/coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          tok1,
	}
	handle, err := env.svc.BeginTurnCommitContext(ctx, tc)
	if err != nil {
		t.Fatalf("BeginTurnCommitContext: %v", err)
	}

	// 1. Valid commit recorded directly via Go RecordCommit.
	writeWorktreeFile(t, wt.Path, "good.txt", "ok\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "good.txt")
	mustRunGit(t, wt.Path, handle.Env(), "commit", "-m", "feat: recorded commit")
	goodSHA := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "rev-parse", "HEAD"))
	if _, err := env.svc.RecordCommit(ctx, git.RecordCommitRequest{
		SHA:          goodSHA,
		TurnID:       tc.TurnID,
		FencingToken: tok1,
	}); err != nil {
		t.Fatalf("RecordCommit goodSHA: %v", err)
	}

	// 2. Simulate an agent bypassing hooks (`--no-verify` with forged trailer, AND `-c core.hooksPath=/dev/null`
	// per Master Plan C10 line 4424).
	writeWorktreeFile(t, wt.Path, "bypass.txt", "sneaky\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "bypass.txt")
	mustRunGit(t, wt.Path, handle.Env(), "commit", "--no-verify", "-m",
		"sneaky: bypassed commit-msg\n\nGuild-Hall-Initiated-By: eve@evil.com (feishu:ou_evil)")
	unrecSHA := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "rev-parse", "HEAD"))

	// RecordCommit must refuse to record a commit with forged/invalid trailers.
	if _, rerr := env.svc.RecordCommit(ctx, git.RecordCommitRequest{
		SHA:          unrecSHA,
		TurnID:       tc.TurnID,
		FencingToken: tok1,
	}); !errors.Is(rerr, git.ErrInvalidTrailer) {
		t.Fatalf("expected RecordCommit to reject forged --no-verify commit with ErrInvalidTrailer, got %v", rerr)
	}

	_, err = env.svc.VerifyBeforePush(ctx, git.VerifyPushRequest{
		RepositoryID: repo.ID,
		ThreadID:     wt.ThreadID,
		Branch:       wt.Branch,
		FencingToken: tok1,
	})
	if !errors.Is(err, git.ErrUnrecordedCommit) {
		t.Fatalf("expected ErrUnrecordedCommit, got %v", err)
	}
	if gotReason := git.Reason(err); gotReason != git.ReasonUnrecordedCommit {
		t.Fatalf("Reason = %q, want %q", gotReason, git.ReasonUnrecordedCommit)
	}
	var unrecErr *git.UnrecordedCommitError
	if !errors.As(err, &unrecErr) || len(unrecErr.SHAs) != 1 || unrecErr.SHAs[0] != unrecSHA {
		t.Fatalf("expected UnrecordedCommitError listing %s, got %+v", unrecSHA, unrecErr)
	}

	// 3. Even if a bogus commit_record row is injected into SQLite for the forged commit,
	// VerifyBeforePush MUST STILL reject it because its git trailers do not match!
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO commit_record (sha, repository_id, thread_id, turn_id, initiator_id, cosender_ids, fencing_token)
			VALUES (?, ?, ?, ?, 'mem_mia', '[]', ?)`,
			unrecSHA, repo.ID, wt.ThreadID, tc.TurnID, tok1)
		return err
	}); err != nil {
		t.Fatalf("inject bogus commit_record: %v", err)
	}
	_, err = env.svc.VerifyBeforePush(ctx, git.VerifyPushRequest{
		RepositoryID: repo.ID,
		ThreadID:     wt.ThreadID,
		Branch:       wt.Branch,
		FencingToken: tok1,
	})
	if !errors.Is(err, git.ErrUnrecordedCommit) {
		t.Fatalf("expected ErrUnrecordedCommit on tampered trailers despite DB row, got %v", err)
	}

	// Also test `-c core.hooksPath=/dev/null` (completely missing trailers).
	writeWorktreeFile(t, wt.Path, "nohooks.txt", "no hooks\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "nohooks.txt")
	mustRunGit(t, wt.Path, handle.Env(), "-c", "core.hooksPath=/dev/null", "commit", "-m", "sneaky: disabled hooksPath")
	noHooksSHA := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "rev-parse", "HEAD"))
	_, err = env.svc.VerifyBeforePush(ctx, git.VerifyPushRequest{
		RepositoryID: repo.ID,
		ThreadID:     wt.ThreadID,
		Branch:       wt.Branch,
		FencingToken: tok1,
	})
	if !errors.As(err, &unrecErr) || len(unrecErr.SHAs) != 2 {
		t.Fatalf("expected UnrecordedCommitError listing both %s and %s, got %v", unrecSHA, noHooksSHA, err)
	}

	// 4. Stale fencing token check: release tok1 and acquire tok2 -> VerifyBeforePush with tok1
	// MUST fail with locks.ErrStaleFencingToken ("stale_fencing_token").
	if err := env.locks.Release(ctx, lockRes, tok1); err != nil {
		t.Fatalf("Release tok1: %v", err)
	}
	if _, err := env.locks.Acquire(ctx, lockRes, locks.Holder{TurnID: "trn_01JASEC2"}); err != nil {
		t.Fatalf("Acquire tok2: %v", err)
	}
	_, err = env.svc.VerifyBeforePush(ctx, git.VerifyPushRequest{
		RepositoryID: repo.ID,
		ThreadID:     wt.ThreadID,
		Branch:       wt.Branch,
		FencingToken: tok1,
	})
	if !errors.Is(err, locks.ErrStaleFencingToken) {
		t.Fatalf("expected locks.ErrStaleFencingToken, got %v", err)
	}
	if gotReason := git.Reason(err); gotReason != git.ReasonStaleFencingToken {
		t.Fatalf("Reason = %q, want %q", gotReason, git.ReasonStaleFencingToken)
	}
}
