// Package larkcli wraps the `lark-cli` binary for Feishu sync commands (backlog, board, Base
// tables 9–14, tasks, approvals, and stage docs).
//
// Spec: Master Plan Part 20 C25 (`lark-cli runner`), Dev Plan §3.4 `larkcli`, §13 `lark-cli sync`,
// built by WP-126 (Dev Plan §22).
//
// Security boundaries:
//   - Strict subcommand and flag allowlist in allow.go; unlisted subcommands, shell metacharacters,
//     and CLI credential flags are refused before spawning a process.
//   - Direct binary execution via exec.CommandContext only (never sh -c).
//   - Identity routing: `--as user` uses a member's short-lived Feishu user token from the token
//     broker (zeroed immediately after invocation); `--as bot` uses the app's tenant access token.
//     Tokens are passed only through the child's isolated environment, never in argv, logs, or errors.
//   - Outbound payloads and captured stderr/errors are scrubbed through feishu.OutputFilter.
package larkcli
