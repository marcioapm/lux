# Agent CLI refresh — protocol findings (2026-12-19)

CLIs: Claude Code **2.1.353** (npm `latest`; `stable` is 2.1.352), Codex **0.179.0**
(npm `latest`, GitHub `rust-v0.179.0`), OpenCode **1.19.6** (npm `latest`; GitHub's
newest `v2.6.x` tags are desktop releases, the CLI npm package stays at 1.19.6).
Models through the llmproxy gateway: Claude `claude-haiku-4-5`; Codex `gpt-5.6-luna`
(the gateway routes it to gpt-6-luna; `gpt-5.4-mini`, `gpt-5-mini`, `gpt-4.1-mini`,
`gpt-5.4-nano` answer "No API key configured for any available provider",
`gpt-5.1-codex-mini` is not routable); OpenCode `llmproxy/claude-haiku-4-5` through a
custom `@ai-sdk/anthropic` provider with `baseURL` `https://llmproxy.absmartly-dev.com/v1`.

Every probe ran the native linux-arm64 binary with an isolated `HOME`/`XDG_*` under
`/tmp/<cli>-home-N`. Probe scripts: `/workspace/out/probes/{claude,codex,opencode}_probe.py`
(+ `probelib.py`, `mcp_server_port.py`); raw logs under `/tmp/probe-logs` (not kept).
"N/N" = runs that showed the fact / runs made.

Legend: **unchanged** / **changed** (old → new) / **new** / **removed**.

---

## 1. Claude Code 2.1.353 (`-p --input-format stream-json --output-format stream-json --verbose`)

| Fact | Status | Evidence |
| --- | --- | --- |
| `--verbose` required, one JSON line per user message | unchanged | every run (verified by running, claude 2.1.353, 20/20) |
| `system/init` carries `session_id`, `cwd`, `model`, `claude_code_version`, `capabilities`, `memory_paths.auto` | unchanged (more keys) | `capabilities` still lists `msg_lifecycle_v1`, `interrupt_receipt_v1`, `interrupt_cancel_queued_v1`; new ones include `interrupt_send_now_v1`, `interrupt_requeue_taken_v1`, `lifecycle_idle_v1` (2.1.353, 20/20) |
| `system/init` is the **first** stdout line | **changed** | the first prompt's `command_lifecycle` `queued`/`started` now come **before** `system/init` (~14 ms earlier). lux already handles it: lifecycle support is learned from the first frame or from init, whichever comes first (`claude.go` `lifecycleFrame`/`init`). 20/20 |
| one `system/init` per process | **changed** | a further `system/init` comes at the start of later turns (after an interrupt; before a `/compact`'s boundary). Same `session_id`. lux ignores repeats (`init` is idempotent). seen in 4/4 runs that had more than one turn |
| turn end = one `result`; `terminal_reason` `completed` | unchanged | 20/20. `result` gains keys (`user_message_uuids`, `queued_turn_count`, `modelUsage`, …); `usage`, `total_cost_usd` still present |
| `command_lifecycle` frames by `command_uuid`: queued / started / completed / cancelled | unchanged | steer during a tool: `queued` at write, `started` 3 ms after the `tool_result`, then steer `completed`, `result`, prompt `completed` (3/3) |
| steer during a tool folds into the running turn, tool not cancelled, one `result` (`num_turns` 2) | unchanged | 3/3 (`result` "done … BANANA") |
| steer during the final step (no tool call follows) → the turn ends, the line runs as the next turn | unchanged | `result` #1, then steer `started` in the same ms, `result` #2 "KIWI" (3/3) |
| control_request interrupt → `control_response` `{still_queued:[…]}`, assistant aborted, `result` | **changed (details)** | during a tool the `result` is `subtype:"error_during_execution"`, `terminal_reason:"aborted_tools"` (was `aborted_streaming` when interrupted mid-stream). A line queued behind the turn is **not cancelled** any more: it is listed in `still_queued`, then `started` right after the aborted `result` and runs as the next turn (3/3). The interrupted prompt gets `cancelled`. lux outcome unchanged: the steer is consumed once, in the next turn; nothing is resent (lux resends only on `cancelled`/`discarded`, which it still handles for older versions) |
| SIGINT ends the turn cleanly, transcript written | **changed (exit code)** | exit code **0** (was 130); aborted `result` (`aborted_tools`), prompt `cancelled`, transcript `.jsonl` present (1/1). lux-fake already exits 0 |
| SIGTERM kills without a `result` | unchanged | exit 143, no `result` (1/1) |
| transcript path `~/.claude/projects/<cwd with / → ->/<session>.jsonl`; `memory_paths.auto` | unchanged | 1/1 |
| `--resume <id>` from a fresh HOME with the transcript copied, from another cwd, keeps context | unchanged | answered "PERIWINKLE" (1/1) |
| `/compact`: `compact_boundary` (trigger, pre/post tokens, `preserved_segment.anchor_uuid`), then synthetic summary `user` line (string content, uuid = anchor), then `<local-command-stdout>` replay, then `result` | unchanged | 1/1; new `system/status` `{"status":"compacting"}` / `{"status":null,"compact_result":"success"}` frames around it and a `system/init` just before the boundary (lux relays them; the compaction still pairs with the line after the boundary) |
| images: base64 `image` blocks before the text | unchanged | "MANGO" (1/1) |
| `--mcp-config` http server with headers; `server/discover` first; tools `mcp__t__echo`; init lists `{"name":"t","status":"connected","source":"dynamic"}` | unchanged | every MCP request carried the header; the model called `mcp__t__echo` (after a `ToolSearch` call: tools are now deferred) (1/1) |
| usage/cost on `result` | unchanged | `usage.input_tokens`/`output_tokens`, `total_cost_usd` |
| Task subagents | new detail | an `Agent` tool call gives `system` `task_started` (`task_id`, `tool_use_id`, `prompt`), the subagent's prompt as a `user` line with `parent_tool_use_id`/`agent_id`, `task_updated` `{status:"completed"}`, `task_notification` (`summary`); the subagent's own steps are not streamed (1/1). lux relays them raw |

Sanitized capture: `internal/adapter/testdata/claude-2.1.353-interrupt.jsonl` (lifecycle
frames before init, a second init, `still_queued` steer run as the next turn).

## 2. Codex 0.179.0 (`app-server`)

| Fact | Status | Evidence |
| --- | --- | --- |
| JSON-RPC over NDJSON, responses without `"jsonrpc"` | unchanged | 15/15 |
| `initialize` → `userAgent` `lux/0.179.0 (…)` (lux's receipt gate, ≥ 0.155) | unchanged | 15/15 |
| `thread/start` → `thread.id`, `thread.path` (rollout `~/.codex/sessions/YYYY/MM/DD/rollout-…-<id>.jsonl`) | unchanged (many more thread keys) | 15/15 |
| turn lifecycle `turn/started` … `turn/completed {turn:{id,status}}` | unchanged; `turn` gains `clientTurnId`, `rootTurnId`, `itemsView`, `error` | status `failed` (with `error.message`) when the provider fails (seen with an unroutable model) |
| `thread/tokenUsage/updated {threadId, turnId, tokenUsage{total,last,modelContextWindow}}` | unchanged (+`cacheWriteInputTokens`) | 15/15 |
| `turn/steer` result `{turnId}`; `clientUserMessageId` → `userMessage` item `clientId` | unchanged | 9/9 |
| **when** the steer's `userMessage` `item/started` comes | **changed** | 0.155.1: when the running tool finished (re-verified today on 0.155.1: 22 s after the steer, right after the command's `item/completed`, 1/1). **0.179.0: 4–6 ms after `turn/steer`, while the command still runs (9/9)**. The shell tool now runs inside code mode's `exec`; a steer ends the `exec` cell's wait (`"Script running with cell ID 1"` tool output), the rollout appends the steer as the next model input, and the model's next step reads it while the command keeps running (then usually calls `wait`). The item is still the moment the model has it, so `lux.input.consumed` stays correct; what changed is that the steer is read **before** the running tool ends. In 1 of 2 runs the steer's own command ran while the first was still running (`steer_tool_order` run 2: `echo STEERED` at 17.6 s, `sleep 20` completed at 29.2 s). `-c features.code_mode_interrupt=false` does not change it (1/1) |
| version that introduced the mid-tool read | bisected | `steer_long` probe (steer 3 s into `sleep 25`): 0.155.1 after the tool, 0.160.0 after, **0.163.0 during**, 0.167.0 during, 0.173.0 during, 0.179.0 during (1/1 each; 0.179.0 also 3/3). Matches the 0.163.0 release note "Send a follow-up while Codex is responding to steer it immediately" / #51835 "Enable code mode interruption by default". `-c features.instant_interrupt=false` restores the old order on 0.179.0 (1/1) |
| interrupt right after a steer the model has read | new consequence | steer mid-tool, wait for its `userMessage` item, interrupt 0.3 s later: turn `interrupted`, the steer's tool never ran, no further turn (2/2). The steer is in the conversation (read), so lux does not resend it; the user sees it consumed and not acted on in that turn. Before 0.163 lux would have resent it as the next turn |
| steer errors `no active turn to steer` / ``expected active turn id `X` but found `Y` `` (-32600) | unchanged | 1/1 |
| malformed thread id → `invalid thread id: …` | unchanged | 1/1 |
| `turn/interrupt` → `status:"interrupted"`; a steer accepted into it is never emitted as an item (dropped) | unchanged | 3/3 (here the interrupt came 0–1 ms after the steer, before code mode could hand it to the model) |
| stop = `turn/interrupt` + close stdin | unchanged | exit 0 in 0.03 s; rollout present; a new process's `thread/resume` returns the turn `interrupted` (1/1) |
| resume after a move (fresh HOME, `~/.codex` copied) | unchanged | "PERIWINKLE" (1/1) |
| cross-process: `turn/start` on an unknown thread → `thread not found: <id>`; `thread/resume` then `turn/start` keeps context | unchanged | "PERIWINKLE" (1/1) |
| compaction (`thread/compact/start` → `{}`): `contextCompaction` item started/completed, no `thread/compacted`, rollout `compacted` entry with `message:""` and `replacement_history` ending in `{"type":"compaction"}` (remote, built-in openai provider) | unchanged | 1/1; payload gains keys (`window_id`, `window_number`, `retained_context`, …), `message` unchanged |
| images `{"type":"localImage","path"}` | unchanged | "MANGO" (1/1) |
| MCP `-c mcp_servers.<n>.url`, `env_http_headers` from Codex's env; `mcpServer/startupStatus/updated` starting → ready | unchanged | 1/1. **Newly verified**: a model-initiated `mcpToolCall` item on the wire `{type:"mcpToolCall", server:"t", tool:"echo", status:"completed", result:{content:[{type:"text",text:"echo: hello"}], structuredContent:null, _meta:null}, error:null}` (was "not verified") |
| subagent: child thread on the same connection (own `threadId`), parent `collabAgentToolCall` item | unchanged | 1 child thread, 2 `turn/started` (1/1) |
| server requests (approvals) | **lux bug (not a Codex change)** | with `approval_policy=on-request` Codex sends `item/commandExecution/requestApproval` (v2) whose decision enum is `accept`/`acceptForSession`/`decline`/`cancel` (same on 0.155.1 and 0.179.0, from `generate-json-schema`). lux answers every request `{"decision":"approved"}` (the legacy `execCommandApproval` value): Codex treats that as a rejection — "The permission request was rejected" (1/1); with `accept` the command ran (1/1 on 0.179.0, 1/1 on 0.155.1). Fixed (see report) |
| `approval_policy="untrusted"` | **removed** | 0.179 exits: `approval_policy = "untrusted" is no longer supported` (lux's harness uses `never`) |
| steer during the final answer (no tool) | joins the turn | one `turn/completed`; the answer restarts and ends "KIWI" (2/2) |
| Responses websocket → HTTP fallback through the proxy | unchanged (operational) | `error` notifications "Reconnecting… n/5" (405 on wss) then HTTPS works |

Sanitized capture: `internal/adapter/testdata/codex-0.179.0-steer-mid-tool.jsonl`.

## 3. OpenCode 1.19.6 (`acp --port <p> --hostname 127.0.0.1`)

| Fact | Status | Evidence |
| --- | --- | --- |
| `initialize`: `protocolVersion:1`, `loadSession`, `mcpCapabilities{http,sse}`, `promptCapabilities{embeddedContext,image}`, `agentInfo.version` | unchanged | 12/12 |
| `session/new` → `sessionId`, `configOptions` | unchanged | 12/12 |
| `session/prompt` result `{stopReason, usage}`; `usage_update` updates | unchanged (usage gains `cachedWriteTokens`; `cachedReadTokens` omitted when 0) | 12/12 |
| HTTP server in the same process; `GET /event` SSE bus | unchanged | 12/12 |
| endpoints lux uses: `POST /session/{id}/prompt_async` (204; `messageID` pattern `^msg`), `GET /session/{id}/message` (`limit`, `before`), `GET /session/status`, `POST /permission/{id}/reply {"reply":"once"\|"always"\|"reject"}` | unchanged | `GET /doc` OpenAPI (162 paths) + by running |
| `prompt_async` stores the message under lux's id and joins the running ACP loop; first assistant `message.updated` with `parentID` = that id is the step that read it, after the running tool | unchanged | 3/3 (same event batch as the tool's `completed`); one `session.idle`; the ACP prompt resolves once |
| `session.status` busy/idle, `session.idle` | unchanged | 12/12 |
| `session/cancel` mid-tool → prompt `stopReason:"cancelled"`, the `prompt_async` steer stored and never answered (`MessageAbortedError` on the step) | unchanged (now verified by running) | 2/2 |
| `session/load` from a fresh HOME with `~/.local/share/opencode` copied replays (`user_message_chunk`, `agent_message_chunk`) and keeps context | unchanged | "PERIWINKLE" (1/1) |
| `/compact` as an ACP prompt compacts; bus `session.compacted {sessionID}`; summary = stored assistant `summary:true` (`mode`/`agent` `compaction`), parent user message has a `compaction` part (`auto:false`) | unchanged | 1/1. `/compact` is **no longer listed** in `available_commands_update` (`customize-opencode`, `init`, `review`) but still works. No `session.next.compaction.*` on the bus |
| images: ACP `image` block; `prompt_async` `file` part with a data URL (model entry needs `attachment:true` + image modality) | unchanged | "MANGO" over ACP, "TULIP" over `prompt_async` (1/1) |
| MCP http server via `session/new` `mcpServers` with `headers` | **verified (connect), partial** | OpenCode connected with the header (`initialize`, `tools/list`, auth ok); the model (haiku) did not call the tool in 1/1 run |
| child sessions: bus `session.created` with `parentID` = the Run's session; `task` tool part `state.metadata.sessionId` = child (new extra key `parentSessionId`); child's tool parts on the bus | unchanged | 1/1 |
| new bus event types | new (ignored by lux) | `catalog.updated`, `integration.updated`, `plugin.added`, `reference.updated` |

Environment note (not a protocol fact): in the Python probe client, the first model step
of a process stalled ~60 s in 6 of ~12 OpenCode runs (OpenCode's log shows the step's
`stream` start, then nothing until 60 s later). Not reproduced with curl (0/4), nor with
a Go client using lux's exact transport, connecting from process start as lux does (0/7),
nor with `OPENCODE_DISABLE_MODELS_FETCH=1`. Unexplained; recorded so nobody chases it as a
lux bug. (`models.opencode.ai` is not on this Run's egress allowlist; OpenCode logs
"Failed to fetch models.dev" and carries on.)

## 4. ACP generic

No CLI change applies; the facts come from the spec (from docs/source), unchanged. OpenCode
still negotiates `protocolVersion: 1`.
