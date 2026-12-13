# Guild Hall Adapter Event Mapping Reference

Spec: Master Plan Part 20 C5 (`adapters`), C5.1 (`Hermes adapter`), C5.2 (`Claude Code adapter`), & C5.3 (`Codex app-server adapter`); Dev Plan §2.4, §3.4 `adapters`; ADR 0014; ADR 0090; ADR 0170.

Every backend event MUST either map to a canonical Guild Hall `stream.proto` event type below or be emitted as `Kind: "unmapped"`, logged (sampled after 100 per turn per C5), and counted in `guildhall_backend_events_total{kind,mapped="false"}`.

---

## 1. Security & Attribution Invariants (Binding — Dev Plan §0.2 items 2–5)

1. **No sender identity in prompts or tool arguments:** `guildd` NEVER sends a member's `member_id`, display `name`, email, `git_email`, or `feishu_open_id` in prompt text, system context, or readable tool arguments. Attribution lives inside `guildd` (SQLite `message`/`turn`/`audit`) and is conveyed to the Guild Hall MCP server strictly via an opaque per-turn bearer token (`X-Guildhall-MCP-Token`).
2. **No secrets on disk or in events:** Provider API keys and OAuth tokens are injected solely into the process environment at spawn time (`*secrets.Secrets`) and are never written to `config.yaml`, launchd plists, logs, or stream events.
3. **Loopback only:** Hermes API servers bind exclusively to `127.0.0.1` on ports `8640–8659`.

---

## 2. Common Guild Hall Event Targets (All Adapters)

| Concept | Guild Hall `Event.type` | `stream.proto` Payload | `WriteIntent` | Notes |
|---|---|---|---|---|
| Turn start | `turn.started` | `TurnPayload` | `false` | Emitted by turn runner / minimal handler when run starts |
| Assistant text chunk | `agent.text.delta` | `AgentText` | `false` | Coalesced in 50 ms `Batch` frames by `stream.Hub` |
| Assistant final text | `agent.text.final` | `AgentText` | `false` | Carries persisted `message_id`; clears streaming buffer |
| Reasoning summary | `agent.reasoning.summary` | `AgentText` | `false` | Replaces current reasoning summary for `item_id` |
| Plan / todo steps | `agent.plan` | `AgentPlan` | `false` | Step states normalized to `pending`, `in_progress`, `completed` |
| Tool call start | `agent.tool.started` | `AgentTool` | `true` for write/shell tools | `state: "running"` |
| Tool call update | `agent.tool.updated` | `AgentTool` | `true` for write/shell tools | Progress or policy permission outcome |
| Tool call end | `agent.tool.ended` | `AgentTool` | `false` | `state: "succeeded"` or `"failed"`, optional `exit_code` |
| Shell / terminal chunk | `agent.terminal.output` | `AgentTerminalOutput` | `true` | Coalesced in 50 ms `Batch` frames by `stream.Hub` |
| File edit / write | `agent.file.changed` | `AgentFileChanged` | `true` | `change`: `added`, `modified`, `deleted`, `renamed` |
| Token & cost usage | `agent.usage` | `AgentUsage` | `false` | Also populates `AdapterEvent.Usage` for `providers.RecordUsage` |
| Question to user | `agent.question` | `AgentQuestion` | `false` | Transitions thread status to `THREAD_STATUS_NEEDS_INPUT` |
| Turn end | `turn.ended` | `TurnPayload` | `false` | Final `TurnState` (`COMPLETED`, `FAILED`, `STOPPED`, `INTERRUPTED`) + `end_reason` |
| Unknown event | `unmapped` | `nil` | `false` | Logged (sampled > 100/turn) and counted; never drops turn |

---

## 3. Hermes HTTP / SSE Protocol & Event Mapping (WP-020)

### 3.1 HTTP Endpoints (`http://127.0.0.1:<8640..8659>`)

| Operation | HTTP Request | Headers | Notes |
|---|---|---|---|
| Health check | `GET /health` | — | Polled every 2 s on startup (timeout 30 s); `200 OK` = ready |
| Ensure session | `POST /v1/sessions` | `X-Hermes-Session-Key: thr_<id>` | Ensures thread-scoped session. `404`/`405`/`501` falls back gracefully to lazy session creation on `/v1/runs` |
| Start turn | `POST /v1/runs` | `X-Hermes-Session-Key: thr_<id>`, `Accept: text/event-stream`, optional `X-Guildhall-MCP-Token` | Request JSON carries only `turn_id`, `input`, optional `system_context`, `model`, `effort`, `attachments`, `mcp_url` (never sender identity). Response streams SSE; run ID comes from `X-Hermes-Run-Id` header and/or `run.started` event |
| Steer turn | `POST /v1/runs/{run_id}/steer` | `X-Hermes-Session-Key: thr_<id>` | Body `{"text": "..."}` (never sender identity). `409`/`412` → `failed_precondition/thread_busy_for_steer`; `501` → `ErrSteerUnsupported` |
| Interrupt turn | `POST /v1/runs/{run_id}/stop` | `X-Hermes-Session-Key: thr_<id>` | Stops the active run cleanly; adapter cancels SSE stream after `kill_grace` (5 s) if server does not close |

### 3.2 Hermes SSE Event Mapping Table

The SSE parser reads standard W3C Server-Sent Events (`event:`, multi-line `data:`, `id:`, `:comments`). If `event:` is empty or `"message"`, the mapper falls back to the JSON payload's `"type"` field.

| Hermes SSE `event` (and aliases) | Expected JSON Fields | Guild Hall `Event.type` | `stream.proto` Payload | `WriteIntent` |
|---|---|---|---|---|
| `run.started` | `run_id`, `session_key`, `model` | *(internal control)* | Captures `run_id` for `Steer`/`Interrupt`; turn runner emits `turn.started` | `false` |
| `text.delta`, `content.delta`, `message.delta`, `assistant.delta` | `item_id`, `delta` or `text` | `agent.text.delta` | `AgentText{turn_id, item_id, text}` | `false` |
| `text.final`, `content.final`, `message.final`, `assistant.final` | `item_id`, `text`, optional `message_id` | `agent.text.final` | `AgentText{turn_id, item_id, text, message_id}` | `false` |
| `reasoning.summary`, `thinking.summary` | `item_id`, `text` or `summary` | `agent.reasoning.summary` | `AgentText{turn_id, item_id, text}` | `false` |
| `plan.updated`, `plan` | `steps: [{title, state}]` | `agent.plan` | `AgentPlan{turn_id, steps}` | `false` |
| `tool.started`, `tool_call.started` | `call_id`, `tool`/`name`, `title`, `input_summary` | `agent.tool.started` | `AgentTool{turn_id, call_id, tool, title, input_summary, state: "running"}` | `true` if write/shell tool |
| `tool.updated`, `tool_call.updated` | `call_id`, `tool`/`name`, `title`, `input_summary`, `output_summary`, `state`, `permission` | `agent.tool.updated` | `AgentTool` (`permission` reflected in `output_summary` when set) | `true` if write/shell tool |
| `tool.ended`, `tool_call.ended`, `tool_call.completed`, `tool.result` | `call_id`, `tool`/`name`, `title`, `output_summary`, `state` (`succeeded`/`failed`), optional `exit_code` | `agent.tool.ended` | `AgentTool` | `false` |
| `terminal.output` | `call_id`, `data` (UTF-8) or `data_base64` | `agent.terminal.output` | `AgentTerminalOutput{turn_id, call_id, data}` | `true` |
| `file.changed` | `path`, `change` (`added`/`modified`/`deleted`/`renamed`), `additions`, `deletions` | `agent.file.changed` | `AgentFileChanged` | `true` |
| `usage`, `run.usage` | `tokens_in`, `tokens_out`, `cost_micro`, optional `model` | `agent.usage` | `AgentUsage{turn_id, tokens_in, tokens_out, cost_micro}` | `false` |
| `question`, `input.required` | `question`, `options` | `agent.question` | `AgentQuestion{turn_id, question, options}` | `false` |
| `run.completed`, `turn.completed`, `done` | optional `usage`, optional `final_text`, optional `item_id` | `turn.ended` (+ optional `agent.usage`) | `TurnPayload{turn: {id, state: COMPLETED}}` | `false` |
| `run.stopped`, `run.cancelled` | optional `reason`, optional `usage` | `turn.ended` | `TurnPayload{turn: {id, state: STOPPED, end_reason}}` | `false` |
| `run.failed`, `error` | `code`, `reason`, `message`, optional `reset_at` (ms UTC) | `turn.ended` | `TurnPayload{turn: {id, state: FAILED, end_reason}}` | `false` |
| `ping`, `heartbeat` (or `:comment`) | — | *(keepalive ignored)* | — | `false` |
| *(any unrecognized event)* | any | `unmapped` | `nil` | `false` |

### 3.3 Write-Intent Tool Classification

`tool.started` and `tool.updated` set `WriteIntent = true` (triggering lazy branch-lock acquisition in C4 `turns`) when the normalized tool name indicates local filesystem mutation or shell execution:
- Shell / terminal: `terminal`, `bash`, `shell`, `sh`, `exec`, `run_command`
- File writes: `write_file`, `edit_file`, `patch_file`, `apply_patch`, `create_file`, `delete_file`, `move_file`, `str_replace_editor`, `file_write`, `file_edit`
- Git mutators: `git_commit`, `git_checkout`, `git_apply`, `git_merge`, `git_rebase`

### 3.4 Disconnect, Error & Rate-Limit Mapping

- **Unexpected EOF or transport read error before a terminal event:**
  - If `Interrupt` was requested on the turn handle → synthetic `turn.ended` with `TURN_STATE_STOPPED`, `end_reason: "stopped"`.
  - Otherwise → synthetic `turn.ended` with `TURN_STATE_FAILED`, `end_reason: "backend_exited"` (error scrubbed of secrets).
- **HTTP `429 Too Many Requests` or `run.failed` with `reason`/`code` in `{"rate_limit", "rate_limited", "quota", "quota_exceeded"}`:**
  - Mapped to `end_reason: "quota"` (canonical `contracts/errors.md` reason) with optional `TurnOutcome.ResetAt` parsed from `reset_at` or `Retry-After` so C8 (`providers`) marks the account window exhausted.

---

## 4. Claude Code `stream-json` Protocol & Event Mapping (WP-103)

### 4.1 Process Model, CLI Flags & Environment (`internal/adapters/claudecode`)

- **Process scope:** One `claude` subprocess per live thread session (`ProcessScope: "session"`, `RunsPerProcess: 1`), bounded strictly by `limits.Caps.ClaudeProcesses()` (`1 / 4 / 6` for `lean / standard / plus`, LRU eviction of idle sessions) and `limits.Caps.ClaudeIdleStop()` (`2m / 5m / 10m`).
- **Process group isolation:** Spawned with `Setpgid: true` on Unix; `Interrupt` sends bidirectional `control_request{subtype: "interrupt"}` plus `SIGINT` to `-pgid` with `KillGrace` (5 s) fallback; `Hibernate` / `Close` / `StopIdle` tear down the entire process group via `SIGTERM` → `KillGrace` → `SIGKILL` to `-pgid`.
- **CLI invocation:**
  ```
  claude -p --input-format stream-json --output-format stream-json --verbose \
    [--resume <session_id>] [--model <m>] \
    [--mcp-config run/turns/<turn>/mcp.json --permission-prompt-tool mcp__guildhall__request_approval] \
    [--permission-mode default] [--append-system-prompt run/turns/<turn>/system-prompt.md]
  ```
- **Environment isolation (Master Plan 10.4, C5.2, Dev Plan §16.6):**
  - `CLAUDE_CONFIG_DIR=$GH/providers/<org>/claude` (mode `0700`, with mode-`0600` non-secret `settings.json` allow/deny rules).
  - `HOME=$GH/providers/<org>/claude/home` (mode `0700`, dedicated per-org `HOME`; never host `~/.ssh`).
  - `PATH=$GH/shims:<toolchain bins>` (shims strictly first).
  - `BASH_DEFAULT_TIMEOUT_MS=600000` and `BASH_MAX_TIMEOUT_MS=600000` (10 min maximum so `guild-shim` build waits do not time out prematurely).
  - `HTTP_PROXY` / `HTTPS_PROXY=http://127.0.0.1:8482` and `NO_PROXY=127.0.0.1,localhost`.
  - Provider secrets (`ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`, or cloud env vars) and `GUILDHALL_TURN_TOKEN` injected strictly via `*secrets.Secrets` into `cmd.Env`; zero sender identity in prompts, system prompt, CLI args, or tool arguments.
- **Stdin messages:** User turns and mid-turn `Steer` calls write `{"type":"user","message":{"role":"user","content":"..."}}` as NDJSON (no sender identity). Per-turn runtime files (`mcp.json`, `system-prompt.md`, mode `0600`) are deleted via `os.Remove` (never `os.RemoveAll`) when the process stops.

### 4.2 Claude Code `stream-json` Event Mapping Table

| Claude Code NDJSON `type` / `subtype` | Expected JSON Fields | Guild Hall `Event.type` | `stream.proto` Payload | `WriteIntent` |
|---|---|---|---|---|
| `system` (`subtype: "init"`) | `session_id`, `model`, `tools` | *(internal control)* | Captures `session_id` for `--resume` after hibernation; counted as `mapped="true"` | `false` |
| `system` (`status`, `compact_boundary`, `hook_*`, `task_notification`) | `session_id` | *(internal control)* | Ignored control framing; counted as `mapped="true"` | `false` |
| `stream_event` → `content_block_delta` (`text_delta`) | `index`, `delta.text` | `agent.text.delta` | `AgentText{turn_id, item_id, text}` | `false` |
| `stream_event` → `content_block_delta` (`thinking_delta`) | `index`, `delta.thinking` | `agent.reasoning.summary` | `AgentText{turn_id, item_id, text}` | `false` |
| `stream_event` → `content_block_start` (`tool_use`) | `content_block.{id,name}` | `agent.tool.started` | `AgentTool{turn_id, call_id, tool, state: "running"}` | `true` for write/shell tools |
| `stream_event` → `message_delta` (with `usage`) | `usage.{input_tokens,output_tokens,cache_*}` | `agent.usage` | `AgentUsage` + `AdapterEvent.Usage` | `false` |
| `stream_event` → `message_start`, `content_block_stop`, `message_stop`, `input_json_delta`, `signature_delta`, `ping` | — | *(internal control)* | Framing tracked internally; counted as `mapped="true"` | `false` |
| `assistant` → block `text` | `message.id`, `content[].text` | `agent.text.delta` | `AgentText` (skipped if identical `message.id` already streamed via `text_delta`) | `false` |
| `assistant` → block `thinking` | `message.id`, `content[].thinking` | `agent.reasoning.summary` | `AgentText` | `false` |
| `assistant` → block `tool_use` (`TodoWrite`) | `input.todos[]` | `agent.plan` + `agent.tool.started` | `AgentPlan{steps}` + `AgentTool` | `false` |
| `assistant` → block `tool_use` (`AskUserQuestion`, `mcp__guildhall__ask_question`) | `input.question` / `input.questions[]` | `agent.question` + `agent.tool.started` | `AgentQuestion` + `AgentTool` | `false` |
| `assistant` → block `tool_use` (other tools) | `id`, `name`, `input` | `agent.tool.started` (or `agent.tool.updated` if started on `content_block_start`) | `AgentTool` (redacted `input_summary`) | `true` for write/shell tools |
| `user` → block `tool_result` (shell tool) | `tool_use_id`, `content`, `is_error`, optional `exit_code` | `agent.terminal.output` + `agent.tool.ended` | `AgentTerminalOutput` + `AgentTool` (`succeeded`/`failed`) | `true` on terminal output |
| `user` → block `tool_result` (file mutator, `!is_error`) | `tool_use_id`, `content` | `agent.file.changed` + `agent.tool.ended` | `AgentFileChanged` + `AgentTool` | `true` on file change |
| `user` → block `tool_result` (read / other tool) | `tool_use_id`, `content`, `is_error` | `agent.tool.ended` | `AgentTool` (truncated & redacted `output_summary`) | `false` |
| `control_request` (`can_use_tool`) / `permission_request` | `request_id`, `tool_name`, `input` | `agent.tool.updated` (+ stdin `control_response`) | `AgentTool{output_summary: "permission: allowed\|denied ..."}`; evaluated by worktree allow-rules + red-line classifier + MCP approval bridge | `true` for write/shell tools |
| `control_response` | `response` | *(internal control)* | Ack for outbound interrupt request; counted as `mapped="true"` | `false` |
| `result` (`subtype: "success"`, `!is_error`) | `session_id`, `result`, `usage`, `total_cost_usd` | `agent.text.final` (if `result` non-empty) + `agent.usage` + `turn.ended` | `TurnPayload{state: COMPLETED}`, `cost_micro = round(total_cost_usd * 1e6)`, `tokens_in = input + cache_creation + cache_read` | `false` |
| `result` (`interrupted` / `stopped` / `cancelled`) | `session_id`, optional `usage` | optional `agent.usage` + `turn.ended` | `TurnPayload{state: STOPPED, end_reason: "stopped"}` | `false` |
| `result` (`is_error: true` or `error_*`) | `error`, `error_code`, `result`, optional `reset_at` | optional `agent.usage` + `turn.ended` | `TurnPayload{state: FAILED, end_reason: "quota"\|"max_turns"\|"backend_down"\|"backend_error"}` | `false` |
| `ping`, `keep_alive`, `heartbeat` | — | *(keepalive ignored)* | — | `false` |
| *(any unrecognized `type` / `subtype` / invalid JSON)* | any | `unmapped` | `nil`; increments `guildhall_backend_events_total{kind="claudecode",mapped="false"}` (sampled log > 100/turn); never crashes turn | `false` |

### 4.3 Claude Code Permissions & Write-Intent Classification

- **Write-intent tools** (`WriteIntent = true`): `Bash`, `shell`, `sh`, `terminal`, `exec`, `run_command`, `Write`, `Edit`, `MultiEdit`, `NotebookEdit`, `write_file`, `edit_file`, `patch_file`, `apply_patch`, `create_file`, `delete_file`, `move_file`, `str_replace_editor`, `file_write`, `file_edit`, `git_commit`, `git_checkout`, `git_apply`, `git_merge`, `git_rebase` (including namespaced `*.tool` or `mcp__*__tool` suffixes).
- **Permission evaluation:** Direct `git push` and access to `$GH/secrets`, `~/.ssh`, or `.git/hooks` are hard-denied. Red-line matches (Master Plan Part 14) and out-of-worktree requests are routed to `ApprovalBridge` (`guildhall.request_approval` authenticated strictly with the opaque per-turn MCP bearer token) or denied when no bridge is configured. Worktree-scoped tools and `mcp__guildhall__*` tools are allowed.

---

## 5. Codex App-Server JSON-RPC 2.0 Protocol & Event Mapping (WP-103)

### 5.1 Process Model, Per-Org Pool & JSON-RPC Methods (`internal/adapters/codex`)

- **Process scope:** One `codex app-server` subprocess per organization (`ProcessScope: "org"`, `RunsPerProcess >= 2`), multiplexing multiple concurrent threads on one stdio JSON-RPC 2.0 connection.
- **Profile caps & LRU eviction:** Strictly bounded by `limits.Caps.CodexProcesses()` (**1** on `lean`, **2** on `standard`, **3** on `plus`) and `limits.Caps.CodexIdleStop()` (**2m / 10m / 15m**). When a new org needs a server at cap, the least-recently-used idle org server (`activeTurns == 0`) is stopped via JSON-RPC `shutdown` + process-group `SIGTERM`/`SIGKILL`; if every live org server has an active turn, `EnsureSession` / `StartTurn` returns `failed_precondition/profile_limit`.
- **Environment isolation (Master Plan 10.4, C5.3):**
  - `CODEX_HOME=$GH/providers/<org>/codex` (mode `0700`, with mode-`0600` `config.toml` setting `cli_auth_credentials_store = "file"`).
  - `HOME=$GH/providers/<org>/codex/home` (mode `0700`).
  - `PATH=$GH/shims:<toolchain bins>` (shims strictly first).
  - `HTTP_PROXY` / `HTTPS_PROXY=http://127.0.0.1:8482` and `NO_PROXY=127.0.0.1,localhost`.
  - Process-level environment carries **only** organization credentials (`*secrets.Secrets`); per-turn working directory (`cwd`) and opaque MCP bearer token (`mcp.bearerToken`) travel solely in `turn/start` parameters. Zero sender identity anywhere.
- **Process group isolation:** Spawned with `Setpgid: true` on Unix; shutdown tears down the full process group via negative-PGID `SIGTERM` → `KillGrace` (5 s) → `SIGKILL`.

| Direction | JSON-RPC Method | Purpose & Notes |
|---|---|---|
| Client → Server | `initialize` | Sent once on org server startup (`clientInfo: {name: "guildhall", version: "1.0.0"}`) |
| Client → Server | `thread/start` | Opens a new Codex thread (`cwd`, `model`, `effort`, optional `baseInstructions`); returns `thread.id` persisted to `thread.executor_session` |
| Client → Server | `thread/resume` | Resumes an existing Codex thread (`threadId`, `cwd`, `model`) after hibernation, LRU eviction, or app-server crash restart |
| Client → Server | `turn/start` | Starts a turn (`threadId`, `turnId`, `input`, `cwd`, `model`, `effort`, `mcp: {url, bearerToken}`); zero sender identity |
| Client → Server | `turn/steer` | Steers a single running turn (`threadId`, `turnId`, `text`, `input`) without affecting sibling threads on the same org process |
| Client → Server | `turn/interrupt` | Interrupts a single running turn (`threadId`, `turnId`) without affecting sibling threads; falls back to synthetic `turn.ended` (`stopped`) after `KillGrace` |
| Client → Server | `shutdown` | Clean org server shutdown before process-group termination |
| Server → Client (Request) | `item/commandExecution/requestApproval`, `execCommandApproval` | Evaluated by `WorktreeApprovalPolicy` (auto-accept in worktree, hard-deny `git push`/secrets/SSH, route red-line/outside to MCP `guildhall.request_approval`); replies `{"decision": "accept"\|"decline"}` and emits `agent.tool.updated` |
| Server → Client (Request) | `item/fileChange/requestApproval`, `applyPatchApproval` | Evaluated by `WorktreeApprovalPolicy` (every path verified inside worktree after symlink resolution); replies `{"decision": "accept"\|"decline"}` and emits `agent.tool.updated` |

### 5.2 Codex JSON-RPC Notification Event Mapping Table

Notifications are demultiplexed by `turnId` (or `turn.id`), falling back to `threadId`, so concurrent turns on one org server stay strictly isolated.

| Codex JSON-RPC Notification `method` | Expected `params` Fields | Guild Hall `Event.type` | `stream.proto` Payload | `WriteIntent` |
|---|---|---|---|---|
| `turn/started`, `thread/started`, `thread/status/changed`, `account/rateLimits/updated`, `turn/diff/updated` | `threadId`, `turnId` | *(internal control)* | Tracked internally; counted as `mapped="true"` | `false` |
| `item/agentMessage/delta` | `itemId`, `delta` (or `text`) | `agent.text.delta` | `AgentText{turn_id, item_id, text}` | `false` |
| `item/reasoning/summaryTextDelta`, `item/reasoning/textDelta` | `itemId`, `delta` (or `text`) | `agent.reasoning.summary` | `AgentText{turn_id, item_id, text}` | `false` |
| `turn/plan/updated`, `item/plan/delta` | `plan[]` or `steps[]` (`step`/`title`, `status`/`state`) | `agent.plan` | `AgentPlan{turn_id, steps}` | `false` |
| `item/started` (`item.type == "commandExecution"`) | `item.{id,command}` | `agent.tool.started` | `AgentTool{tool: "commandExecution", input_summary, state: "running"}` | `true` |
| `item/started` (`item.type == "fileChange"`) | `item.{id,changes[]}` | `agent.tool.started` | `AgentTool{tool: "fileChange", state: "running"}` | `true` |
| `item/started` (`item.type == "mcpToolCall"`) | `item.{id,server,tool}` | `agent.tool.started` | `AgentTool{tool, state: "running"}` | `true` for write/shell tools |
| `item/started` (`agentMessage`, `reasoning`, `userMessage`) | `item.id` | *(internal control)* | Counted as `mapped="true"` | `false` |
| `item/commandExecution/outputDelta` | `itemId`, `delta` | `agent.terminal.output` | `AgentTerminalOutput{turn_id, call_id, data}` | `true` |
| `item/fileChange/outputDelta` | `itemId`, `delta` | `agent.tool.updated` | `AgentTool{tool: "fileChange", output_summary, state: "running"}` | `true` |
| `item/completed` (`commandExecution`) | `item.{id,status,exitCode,aggregatedOutput}` | `agent.tool.ended` | `AgentTool{state: "succeeded"\|"failed", exit_code}` | `false` |
| `item/completed` (`fileChange`) | `item.{id,status,changes[{path,kind,additions,deletions}]}` | `agent.file.changed` (per file, when not failed) + `agent.tool.ended` | `AgentFileChanged` + `AgentTool` | `true` on file change |
| `item/completed` (`mcpToolCall`) | `item.{id,server,tool,status,output}` | `agent.tool.ended` | `AgentTool` | `false` |
| `item/completed` (`agentMessage`) | `item.{id,text}` | `agent.text.final` | `AgentText{turn_id, item_id, text}` | `false` |
| `item/completed` (`reasoning`) | `item.{id,summary,text}` | `agent.reasoning.summary` | `AgentText` | `false` |
| `thread/tokenUsage/updated` | `tokensIn`, `tokensOut`, `costMicro` (or nested `tokenUsage.{last\|total}.{inputTokens,outputTokens}`) | `agent.usage` | `AgentUsage` + `AdapterEvent.Usage` | `false` |
| `item/tool/requestUserInput`, `turn/inputRequired` | `question`, `options` (or `questions[]`) | `agent.question` | `AgentQuestion` | `false` |
| `turn/completed` (`status: "completed"`) | `turn.{id,status}` | `turn.ended` | `TurnPayload{state: COMPLETED}` | `false` |
| `turn/completed` (`status: "interrupted"\|"cancelled"\|"stopped"`) | `turn.{id,status}` | `turn.ended` | `TurnPayload{state: STOPPED, end_reason: "stopped"}` | `false` |
| `turn/completed` (`status: "failed"`) | `turn.{id,status,error.{code,message,resetAt}}` | `turn.ended` | `TurnPayload{state: FAILED, end_reason: "quota"\|"backend_down"\|"backend_error"}` | `false` |
| `error` (`willRetry: false`) | `code`, `message`, optional `resetAt` | `turn.ended` | `TurnPayload{state: FAILED, end_reason}` | `false` |
| *(app-server unexpected EOF / crash)* | — | synthetic `turn.ended` on every in-flight turn | `TurnPayload{state: FAILED, end_reason: "backend_exited"}`; org server removed & auto-restarted with `thread/resume` on next turn | `false` |
| *(any unrecognized notification method / invalid JSON)* | any | `unmapped` | `nil`; increments `guildhall_backend_events_total{kind="codex",mapped="false"}` (sampled log > 100/turn); never crashes turn | `false` |

### 5.3 Unmapped-Event Metric Accounting (All Adapters)

Every adapter records mapped vs unmapped events through `adapters.MetricsRecorder.IncEvent(kind, mapped)`:
- Metric: `guildhall_backend_events_total{kind="hermes|claudecode|codex|acp",mapped="true|false"}`.
- Unknown payloads emit `AdapterEvent{Kind: "unmapped", Payload: nil, RawBackendEvent: <name>}` and never drop or crash the active turn.
- Warning logs for unmapped events are emitted verbatim up to 100 per turn and sampled every 50th occurrence thereafter (Master Plan C5).

---

## 6. Future Adapters

- **ACP (`internal/adapters/acp`)**: generic ACP stdio mapping — WP-303.
