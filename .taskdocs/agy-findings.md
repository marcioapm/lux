# agy (Antigravity CLI) 1.6.1 — protocol findings for lux

Probed 2026-12-19 on linux arm64 with agy 1.6.1
(`https://storage.googleapis.com/antigravity-public/antigravity-cli/1.6.1-5833254750781440/linux-arm/cli_linux_arm64.tar.gz`,
sha512 `285b6105…cd474`, verified against the updater manifest). The tarball
holds one file, `antigravity` (a 348 MB static-ish Go ELF, dynamically
linked against glibc only); `agy` is the name the installer gives it.
Every probe ran `antigravity acp` (or print mode) with an isolated
`HOME=/tmp/agy-*`, `XDG_*` under it, and only the gateway variables:

```
AGY_LLM_GATEWAY_URL=https://llmproxy.absmartly-dev.com
AGY_LLM_GATEWAY_API_KEY=<key>
AGY_LLM_GATEWAY_WIRE_PROTOCOL=genai
AGY_LLM_GATEWAY_MODELS=claude-haiku-4-5,gemini-3.1-flash-lite
```

Model: `claude-haiku-4-5` (first entry of `AGY_LLM_GATEWAY_MODELS` is the
session's default model). Probe client and scripts:
`/workspace/out/probes/` (`acpc.py` is the JSON-RPC client; `p1`…`p9`,
`mcp_http.py`). "N/N" counts the runs that showed the fact.

## 1. Auth — verified by running (agy 1.6.1, 20+/20+)
- `agy acp` works in gateway mode with **no Google login and no
  `authenticate` call**: `initialize` → `session/new` → `session/prompt`
  succeeded on a fresh empty HOME in every run. The log says
  `applyAuthResult: email=, authMethod=gateway`.
- `initialize` still advertises `authMethods` (oauth-personal,
  gemini-api-key, agent-platform); lux must not call `authenticate`.
- Without the gateway variables, `session/new` fails at once with
  JSON-RPC error `-32000 Authentication required` (no browser, no hang;
  1/1). Print mode without them instead prints a Google OAuth URL and
  waits 60 s for a code on stdin (1/1, timed out, nothing entered) — another
  reason not to use print mode.
- Only outbound connection seen during turns: the gateway host
  (`ss -tnp` on the agy pid: one ESTAB to the gateway; every URL in the logs
  is the gateway) (1/1 ss, 15/15 logs).
- No `~/.gemini` files are needed in advance. agy creates on first start:
  - **state**: `~/.gemini/antigravity-cli/conversations/<id>.db` (SQLite: the
    conversation, enough on its own to resume — see 7),
    `brain/<id>/` (transcript.jsonl, step outputs), `annotations/`,
    `conversation_summaries.db`, `implicit/`, `media_cas/`, `log/`.
  - **config / regenerated**: `~/.gemini/config/config.json` (plugins),
    `~/.gemini/config/.migrated`, `~/.gemini/config/projects/`,
    `~/.gemini/antigravity-cli/{installation_id,jetski_state.pbtxt,cache/onboarding.json,builtin/,bin/agentapi,telemetry_force_disabled}`.
  - It reads, if present, `~/.gemini/antigravity-cli/settings.json` and
    `~/.gemini/config/mcp_config.json`.
  - `~/.config/antigravity/plugin-secrets.json` is named in the log
    (file-based secret storage) but was never created.
- The gateway key is not written anywhere under HOME (grep of every probe
  HOME for the key: 0 hits).

## 2. Session and turn messages — verified by running (agy 1.6.1, 15+/15+)
- `session/new {cwd, mcpServers}` → `{sessionId (UUID), models
  {availableModels, currentModelId}, modes {currentModeId: default,
  availableModes: default|accept-edits|auto|plan}, configOptions}`.
- `session/prompt` → `{stopReason, usage {inputTokens, outputTokens,
  cachedReadTokens, cachedWriteTokens, thoughtTokens, totalTokens}}`.
- `session/update` kinds seen: `available_commands_update` (14 slash
  commands incl. `compact`), `usage_update {used, size}` (context
  window; per model step with `_meta.antigravity.turnUsage {…tokens}`),
  `agent_thought_chunk` / `agent_message_chunk` (text, with `messageId:
  "step-N"`), `session_info_update {title}`, `tool_call` /
  `tool_call_update` (ACP fields plus agy's own `name`, `args`; statuses
  in_progress → pending (awaiting permission) → in_progress → completed;
  `rawOutput {output, exit_code}`). `user_message_chunk` only in a
  `session/load` replay. No `plan` update was seen.
- No agent→client request other than `session/request_permission`; no
  other notification method.

## 3. Permissions — verified by running (agy 1.6.1, 3/3)
- `session/request_permission` is sent for `run_command` and for MCP tool
  calls (`call_mcp_tool`), with options
  `[{optionId: allow, kind: allow_once}, {optionId: deny, kind: reject_once}]`.
  lux's policy (first `allow_once`) answers it and the tool runs.
- Writing a file in the workspace asked nothing (default mode).
- `--dangerously-skip-permissions` suppresses the requests (tools ran with
  no request; 6/6) — not needed with lux's policy.
- Nothing blocks a headless Run: no trust/folder/update/telemetry prompt
  on ACP. The model's `ask_question` tool does not send a request: the
  turn ends `end_turn` with the question as reply text (1/1).

## 4. Input during a turn — verified by running (agy 1.6.1, 5/5)
- A second `session/prompt` while one runs is **joined into the running
  turn and read at the agent's next model step**: during a 10 s
  `sleep` tool call the steer "append BANANA" was read by the step after the
  tool (reply `FIRST BANANA`); during pure text generation it was read by
  the next step (`step-3`) of the same loop (reply ended with `KIWI`); two
  steers: `FIRST BANANA CHERRY`.
- **Resolution order**: when a new `session/prompt` arrives, agy at once
  (≤5 ms) resolves the *previous* pending `session/prompt` with
  `{stopReason: end_turn}` (with the usage so far, or no usage at all),
  and only the **last** prompt resolves when the loop really ends, with
  the real `stopReason` and the turn's usage (5/5). After a cancel the last
  one resolves `cancelled` while the earlier ones resolved `end_turn`
  (2/2). So "the turn ended" = every prompt resolved, and the turn's
  stop reason / usage are the last resolved prompt's, not the first's.
- **No receipt**: nothing on ACP says when a steer was read (the steer is
  not echoed as `user_message_chunk`; the early `end_turn` of the
  previous prompt is sent when agy queues the steer, before any step read
  it). No `_meta`/extension method for steering was advertised.
- Empty prompts are refused (`-32602 Empty prompt`), so an empty
  "carry" prompt cannot be used to make agy run unread steers (1/1).
- Sending an unread steer again as a new prompt after a cancel runs it
  once (the model saw both copies and ran the command once, 1/1).
- Print-mode stream-json (`{"event":"user","message":{"role":"user","content":"…"}}`
  lines) runs a message sent during a turn **as the next turn** (two
  `result` events: `FIRST`, then `FIRST BANANA`) (1/1): worse than ACP.

## 5. Interrupt — verified by running (agy 1.6.1, 3/3)
- `session/cancel` ends the turn at once: the prompt resolves
  `{stopReason: cancelled, usage}` within ~5 ms; the process stays up and
  the next `session/prompt` works.
- The tool's process (`bash -c 'sleep 60…'`, which agy runs in its own
  session/process group) is gone after the cancel.
- **Unread steers survive a cancel**: steers joined into a turn that is
  cancelled before a step read them are committed to the conversation as
  user inputs, and the next turn's first step reads them (asked afterwards
  "which words did I ask you to remember": `MANGO` 1/1, `MANGO, LEMON` 1/1;
  transcript shows them as `USER_INPUT` steps written at the cancel). agy
  does not run them by itself: they are read only when a next prompt comes.

## 6. Stop — verified by running (agy 1.6.1, 3/3 per method)
- Closing stdin, SIGTERM, SIGINT — mid-turn, during a tool call — each:
  exit 0 within 60 ms, no process left (tool killed), conversation saved
  (`session/load` afterwards recalls the word told before the stop, 2/2
  checked). On SIGTERM/SIGINT agy first answers the pending prompt with
  `end_turn`.

## 7. Resume — verified by running (agy 1.6.1, 6/6)
- New process, same HOME, `session/load {sessionId, cwd, mcpServers}`:
  replays the history as `session/update`s **before** the response
  (`user_message_chunk`, `agent_thought_chunk`, `agent_message_chunk`,
  `tool_call` with status completed), then `available_commands_update`,
  `usage_update`, `session_info_update` after it; the conversation is intact
  (asked for the word: `PELICAN`).
- `session/resume` (same params) restores without replay (only
  `available_commands_update`, `session_info_update`); also intact. lux
  uses `session/load` (generic ACP); both work.
- **Move to another host**: `~/.gemini` copied into a different HOME
  path, with a different `cwd`: `session/load` works, conversation intact
  (2/2). Copying only `~/.gemini/antigravity-cli/conversations/<id>.db`
  into an empty HOME is enough (1/1).
- State volume: `$HOME/.gemini` (the conversation is in
  `$HOME/.gemini/antigravity-cli/conversations/`). Size after a 2-turn
  session: 1.6 MB, of which 1.0 MB is the re-extracted `builtin/`; the
  conversation db 448 KB.

## 8. Shared server — verified by running (agy 1.6.1, 15+/15+)
- `agy acp` does **not** attach to or spawn a shared `agy server`: the log
  shows `Starting language server process with pid <the acp pid>` (embedded,
  same process), listening on a random localhost port. After every stop
  `ps` shows no agy process left.
- `acp` does not accept `--no-server` (it prints the acp usage and exits 0);
  it is not needed. (`AGY_ENABLE_SHARED_SERVER` exists in the binary; never
  set.)

## 9. Images — verified by running (agy 1.6.1, 1/1)
- An ACP `image` block (`{type: image, mimeType: image/png, data}`) in
  `session/prompt`: the model read the word in the PNG (`TIGER`). An image
  block without `data` is refused `-32602 Invalid prompt`.

## 10. Compaction — verified by running (agy 1.6.1, 1/1); signal: none
- `/compact` sent as a prompt compacts (cheap way to force one): the turn
  ends `end_turn` with **no reply text and no ACP update saying so** (only
  `usage_update`). The conversation survives (asked afterwards: `WALRUS`).
- The summary is written to `~/.gemini/antigravity-cli/brain/<id>/.system_generated/logs/transcript.jsonl`
  as a step `{"type":"CHECKPOINT","source":"SYSTEM","content":"# Resuming from a compaction …"}`.
- Print mode: not checked (stream-json `step_type`s seen: `user_input`,
  `agent_response`, `tool`) — unverified whether it names a checkpoint.

## 11. Subagents — verified by running (agy 1.6.1, 1/1)
- `invoke_subagent` runs a child conversation (a second `conversations/<id>.db`
  appears), shown on ACP only as the parent's `tool_call`/`tool_call_update`
  (`name: invoke_subagent`, `args {Prompt, Role, Model}`) with no result
  content; no update carries another sessionId. The child's steps are not on
  ACP.

## 12. Process / environment — verified by running (agy 1.6.1)
- No TTY needed (stdin/stdout pipes, 20+/20+).
- Writes only under `$HOME/.gemini` (+ `/tmp`): a find for files newer than
  the probe start outside the probe dirs found none (1/1).
- No sibling files needed: the tarball has one binary. agy writes
  `~/.gemini/antigravity-cli/bin/agentapi`, a shell wrapper that execs its
  own path (`exec "/path/to/antigravity" agentapi "$@"`).
- Self-update: **ACP mode never started the updater** (no `updater/` or
  `last_check.timestamp` in any acp HOME, 15+/15+). **Print mode** spawned a
  background update process (`auto_updater.go: Spawned background update
  process`) on its first run (1/1). The binary has `AGY_CLI_DISABLE_AUTO_UPDATE`
  (unverified effect).
- Telemetry: agy writes `telemetry_force_disabled` in gateway mode by itself;
  `acp --disable-telemetry` exists. No telemetry connection was seen.

## 12b. Background shell tasks — verified by running (agy 1.6.1, 2/2)
- A command that outlasts `WaitMsBeforeAsync` continues as a background task:
  the model may end its step ("running in the background"), and the result
  is read by a later step **in the same turn** (one `session/prompt`
  answer). lux's activity stays busy throughout.

## 13. ACP vs print-mode stream-json — recommendation: ACP
- stream-json events: `init {model, cwd, tools}`, `step_update
  {step_index, state ACTIVE|DONE, step_type user_input|agent_response|tool,
  text_delta, tool_info, usage}`, `result {status, response, num_turns,
  usage}`. Input lines `{"event":"user","message":{"role":"user","content":…}}`.
- ACP is better for every lux verb: mid-turn input joins the running turn
  (stream-json runs it as the next turn), `session/cancel` interrupts a turn
  and keeps the process (stream-json has no cancel message besides SIGINT,
  unverified), `session/load` resume with replay, images, MCP over the
  protocol, permissions answered by policy; print mode needs `-p=` quirks,
  starts the self-updater and, without gateway env, waits on an OAuth code.
  Neither gives a steer receipt or a compaction signal.

## Security finding — verified by running (agy 1.6.1, 1/1 each)
- **MCP header values given over ACP are persisted**: `mcpServers[].headers`
  from `session/new` were found verbatim in the conversation db (`steps`,
  `gen_metadata`, `executor_metadata` blobs) — that is on the state volume,
  so a secret header would be snapshotted.
- The same server given in `~/.gemini/config/mcp_config.json`
  (`{"mcpServers": {"<name>": {"serverUrl": "...", "headers": {...}}}}`) —
  also as a symlink to a read-only file elsewhere — works (tool called,
  header sent) and the value is **not** copied anywhere under HOME.
- A plugin, `~/.gemini/config/plugins/<name>/{plugin.json,mcp_config.json}`,
  both files symlinks to read-only files elsewhere, also works and copies
  nothing (1/1); a dangling link is ignored (1/1). `${VAR}` in a header is
  not expanded (1/1).
  → the agy adapter writes MCP servers as the plugin `lux-mcp` (credential
  files on the secrets tmpfs, linked into HOME) and sends `mcpServers: []`
  over ACP. Real run through the adapter: tool called, token in no file.

## Default model — verified by running (agy 1.6.1, 2/2)
- The session's model is the first entry of `AGY_LLM_GATEWAY_MODELS`
  (both orders tried).
