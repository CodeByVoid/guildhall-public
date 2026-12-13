// Package git implements the Guild Hall git service (Master Plan Part 20 C10; Dev Plan §3.4, §22 WP-107, WP-108).
//
// Responsibilities built in WP-107:
//   - Bare repository mirror management under $GH/repos/, deduplicated per-project/repo Fetch,
//     and the 5-minute background fetch loop bounded by git.max_procs (1/2/4 per profile).
//   - Per-thread branches (gh/<project>/<thread-slug>) and worktrees under $GH/worktrees/<project>/<thread-id>/,
//     enforcing limits.Caps.WorktreesActiveCap() (12 active on disk-small, 0 = unlimited on disk-normal)
//     with a strict FIFO wait queue ("Worktree limit reached"), and clean teardown via
//     `git worktree remove --force` + internal/cleanup.Deleter (zero os.RemoveAll).
//   - Worktree hooks installed via core.hooksPath ($GH/hooks/): prepare-commit-msg (appending the
//     exact five Master Plan 9.2 trailers from HMAC-authenticated hub turn files), commit-msg
//     (rejecting forged, missing, or tampered trailers), post-commit (reporting commits to
//     /internal/git/v1/RecordCommit), and pre-push (unconditionally failing with "push through Guild Hall").
//   - SQLite commit_record persistence and VerifyBeforePush (verifying locks.Check fencing tokens
//     and every commit in the push range against commit_record and actual commit trailers).
//   - Strict guild.yaml reader and validator (R25, Dev Plan §21.11.1) with clean defaults when absent.
//
// Responsibilities built in WP-108:
//   - Outbox-backed Git and GitHub intents (git.push, git.open_pr, git.comment_pr, git.merge_pr,
//     git.backup_push) authenticated with narrowed single-repository `guildhall-hub` GitHub App
//     installation tokens (R10), never auto-replayed on crash (§0.2 item 10) and never leaking
//     credentials into .git/config, argv, environment, or logs.
//   - Structured PR body rendering (Master Plan 9.3, never leaking private-thread content), label
//     `guild-hall`, open-PR deduplication on head branch, and SQLite `pr_record` persistence.
//   - `guildhall/non-author-review` commit status evaluation and 60-second polling (Master Plan 9.4),
//     excluding all initiating accounts (plus co-senders when configured per repository) and
//     supporting per-repository solo mode ("Solo mode: no second reviewer").
//   - Nightly and on-demand push of unpushed local thread branches to `refs/guildhall/backup/<thread>`
//     through the outbox without touching main or PR branches (Master Plan 11.7).
package git
