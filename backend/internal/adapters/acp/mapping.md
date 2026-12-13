# Generic ACP Stdio Adapter & Antigravity Event Mapping Reference (WP-303)

Spec: Master Plan 3.5, 5.3, 10.5 (Q22), Part 20 C5 & C5.4, Part 21.5 (R46); Dev Plan §3.4 (`adapters`, ACP adapter); ADR 0395.

Every inbound ACP JSON-RPC notification MUST either map to a canonical Guild Hall `stream.proto` event below or be emitted as `Kind: "unmapped"`, logged (sampled after 100 per turn per C5), and counted in `guildhall_backend_events_total{kind="acp",mapped="false"}`.

---

## 1. Process Model, Isolation & V6 Lean Shared Slot

- **Process scope:** One ACP subprocess per live thread session (`ProcessScope: "session"`, `RunsPerProcess: 1`), bounded strictly by `limits.Caps.ACPProcesses()` (`1 / 2 / 3` for `lean / standard / plus`) and `limits.Caps.ACPIdleStop()` (`2m / 5m / 10m`).
- **V6-13 8 GB lean allowance:** ACP is **ALWAYS allowed on `lean`** (`Caps.AcpAllowed() == true`, zero lean refusal). On `lean`, Codex and ACP share the second coding executor slot (`codex_live + acp_live <= 1`). When the shared slot is busy, the later turn waits in FIFO order with `turn.wait.agentSlot` (`"Waiting for an agent slot · {n} ahead"`) and starts automatically when the first ends. Only an agent explicitly marked `Needs16GB` (measured peak RSS exceeding ~0.45 GB) is refused on `lean` with `failed_precondition/profile_limit`.
- **Q22 Antigravity vendor terms check gate:** Antigravity (`agy acp` / vendor `"antigravity"`) MUST NOT start a session or turn until `providers.Service.RecordTermsCheck` has been recorded in the pre-launch checklist for that provider account; otherwise `EnsureSession` and `StartTurn` fail closed with `failed_precondition/terms_not_accepted`.
- **Process group isolation:** Spawned with `Setpgid: true` on Unix (`exec_unix.go`); teardown kills the entire process group via `-pgid` `SIGTERM` -> `KillGrace` (5 s) -> `SIGKILL`.
- **Environment isolation:**
  - `GUILDHALL_PROVIDER_CONFIG_DIR=$GH/providers/<org>/acp` (mode `0700`)
  - `HOME=$GH/providers/<org>/acp/home` (mode `0700`, dedicated per-org home; never host `~/.ssh`)
  - `PATH=$GH/shims:<toolchain bins>` (shims strictly first)
  - `HTTP_PROXY` / `HTTPS_PROXY=http://127.0.0.1:8482`, `NO_PROXY=127.0.0.1,localhost`
  - Provider credentials and `GUILDHALL_TURN_TOKEN` injected strictly via `*secrets.Secrets`; **zero sender identity** in prompts, system context, MCP server definitions, env, or tool arguments.

---

## 2. ACP JSON-RPC 2.0 Methods

| Direction | Method | Purpose & Notes |
|---|---|---|
| Client -> Agent | `initialize` | Negotiates protocol version `1` and discovers `agentCapabilities.loadSession` |
| Client -> Agent | `session/new` | Creates a thread-scoped session (`cwd`, `mcpServers`); returns `sessionId` |
| Client -> Agent | `session/load` | Resumes a hibernated session (`sessionId`, `cwd`, `mcpServers`) when `loadSession == true` |
| Client -> Agent | `session/prompt` | Executes one turn (`sessionId`, `prompt: [{type: "text", text}]`); zero sender identity |
| Client -> Agent (Notification) | `session/cancel` | Cancels an active turn cleanly on `Interrupt` |
| Agent -> Client (Request) | `session/request_permission` | Evaluated by `WorktreePermissionPolicy` (worktree containment, hard-deny `git push`/secrets/SSH/`.git/hooks`, red-line & out-of-worktree routing to MCP `guildhall.request_approval`); responds with `{"outcome": {"outcome": "selected", "optionId": "allow_once"|"reject_once"}}` and emits `agent.tool.updated` |

Note: `Capabilities().Steer` is `false`; calling `Steer` returns `adapters.ErrSteerUnsupported` so relay queues the message.

---

## 3. ACP `session/update` & Result Event Mapping Table

| ACP Notification / `sessionUpdate` | Expected Fields | Guild Hall `Event.type` | `stream.proto` Payload | `WriteIntent` |
|---|---|---|---|---|
| `current_mode_update`, `available_commands_update`, `config_option_update`, `session_info_update`, `user_message_chunk` | — | *(internal control)* | Counted as `mapped="true"` | `false` |
| `agent_thought_chunk` | `content.{text}` / `text` | `agent.reasoning.summary` | `AgentText` | `false` |
| `agent_message_chunk` | `content.{text}` / `text` | `agent.text.delta` | `AgentText` (buffered for final `agent.text.final`) | `false` |
| `plan` | `entries[].{content,status}` | `agent.plan` | `AgentPlan` | `false` |
| `tool_call` | `toolCallId`, `title`, `kind`, `rawInput`, `locations` | `agent.tool.started` | `AgentTool{state: "running"}` | `true` for `edit`/`delete`/`move`/`execute` or write-intent tools |
| `tool_call_update` (non-terminal) | `toolCallId`, `status`, `content` | optional `agent.terminal.output` + `agent.tool.updated` | `AgentTerminalOutput` + `AgentTool{state: "running"}` | `true` for write/shell |
| `tool_call_update` (terminal: `completed`/`failed`) | `toolCallId`, `status`, `exitCode`, `content` (`diff`/`terminal`), `locations` | optional `agent.file.changed` + optional `agent.terminal.output` + `agent.tool.ended` | `AgentFileChanged`, `AgentTerminalOutput`, `AgentTool{state: "succeeded"|"failed"}` | `true` on file/terminal |
| `usage_update`, `token_usage`, `usage` | `tokensIn`/`inputTokens`, `tokensOut`/`outputTokens`, `costMicro`, `model` | `agent.usage` | `AgentUsage` + `AdapterEvent.Usage` | `false` |
| `input_required`, `question` | `question`, `options` | `agent.question` | `AgentQuestion` | `false` |
| `session/request_permission` | `toolCall`, `options` | `agent.tool.updated` (+ JSON-RPC outcome reply) | `AgentTool{output_summary: "permission: allowed|denied ..."}` | `true` for write/shell |
| `session/prompt` result (`end_turn`, `max_tokens`, `cancelled`, `refusal`) | `stopReason`, optional `usage` | `agent.text.final` (if chunks streamed) + optional `agent.usage` + `turn.ended` | `AgentText`, `AgentUsage`, `TurnPayload` | `false` |
| *(any unrecognized `sessionUpdate` or notification method)* | any | `unmapped` | `nil`; increments `guildhall_backend_events_total{kind="acp",mapped="false"}` | `false` |
