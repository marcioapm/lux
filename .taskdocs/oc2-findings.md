# OpenCode 2.x through lux's `opencode` adapter — findings

All facts: OpenCode **2.6.4**, linux-arm64 native binary from npm
`@opencode/cli-linux-arm64@2.6.4` (sha256 of `package/bin/opencode`
`a1cff60557f9e7d24bf25be40f791d8ce7f588a741b18fe30878dca33558ace0`), source
read at github.com/anomalyco/opencode tag `v2.6.4` (commit `a448ad5c`).
Every probe ran with an isolated `HOME`/`XDG_*` under `/tmp/oc2-home-N`,
the inherited `OPENCODE_*` variables unset, model `claude-haiku-4-5` through
the llmproxy gateway, bounded with `timeout`. Probe scripts:
`/workspace/out/probes/acp_probe.py` (ACP client; scenarios init, prompt,
steer, steer1, steerfinal, steer2prompt, cancel, image, perm, child, compact,
mcp, remember, load, permext), `proc_probe.py` (process lifecycle),
`mcp_server.py` (HTTP MCP server checking a header).

"N/N" = runs that showed the fact / runs made.

## 0. Command line and configuration

- `opencode acp --port P --hostname H` exits 1: `Unrecognized flag: --port in
  command opencode acp` (and `--hostname`). verified by running (2.6.4, 2/2).
  So every lux opencode Run on 2.x dies at start today.
- `opencode acp` takes only `--login`; root flags `--auto`, `--standalone`
  are refused before or after `acp` (`Unrecognized flag: --auto in command
  opencode acp`, exit 1). verified by running (2.6.4, 4/4).
- `opencode <anything> --version` prints the version and exits 0 without
  reading stdin: 2.x prints `opencode v2.6.4`, 1.19.6 prints `1.19.6`
  (also `opencode acp --version` for both). 77 ms for 2.x, 380 ms for 1.x.
  verified by running (2.6.4 and 1.19.6, 1/1 each).
- Paths (`opencode debug paths`): config `$XDG_CONFIG_HOME/opencode`, data
  `$XDG_DATA_HOME/opencode`, conversation database
  `$XDG_DATA_HOME/opencode/opencode.db` (SQLite; tables `session_v2`,
  `session_message`, `session_inbox`, …), state `$XDG_STATE_HOME/opencode`,
  same roots as 1.x. verified by running (2.6.4, 1/1).
- Config file: 2.x reads `~/.config/opencode/opencode.json(c)` and migrates
  a 1.x config: a 1.x `provider` block (`npm`, `options.baseURL`,
  `options.apiKey`, `models`) is rewritten to 2.x `providers`
  (`package: aisdk:@ai-sdk/anthropic`, `settings.apiKey/baseURL`); `model:
  "llmproxy/claude-haiku-4-5"` works. `{env:VAR}` substitution works in it
  (`apiKey: "{env:LLMPROXY_API_KEY}"`). verified by running (2.6.4, many
  runs; `opencode debug config` shows the migrated document). The harness's
  existing 1.x-style `LUX_TEST_OPENCODE_CONFIG` therefore works unchanged;
  keys may also live in config (or `{env:}`) instead of `auth.json`.
- 2.x reads a 1.x `$XDG_DATA_HOME/opencode/auth.json` (`{"<provider>":
  {"type":"api","key":…}}`) for a config provider with no `apiKey`: the
  turn ran against the gateway; the file is left in place. verified by
  running (2.6.4, 1/1). So the harness's three `LUX_TEST_OPENCODE_*`
  variables (auth.json, opencode.json, model) work unchanged for 2.x.

## 1. Background service — `acp` always runs a private server

- `opencode acp` never touches the background service. Its handler
  (`packages/cli/src/commands/handlers/acp.ts`) always calls
  `Standalone.start()`, which spawns `opencode serve --stdio --port 0` as a
  child with a random Basic-auth password in `OPENCODE_PASSWORD`, a stdin
  pipe as its ownership lease ("The server treats EOF on this pipe as the
  end of its ownership lease"), `killSignal SIGTERM`, `forceKillAfter 3 s`.
- Process tree during a session: `opencode acp` (pgid = its pid) → `opencode
  serve --stdio --port 0` (its **own** pgid), listening on
  `127.0.0.1:<ephemeral>`. No `service.json` written, nothing in
  `$XDG_STATE_HOME/opencode`. verified by running (2.6.4, 6/6).
- Stdin close → `acp` exits 0 and the private server is gone within 0.5 s;
  SIGTERM to `acp` (exit 143) and SIGKILL (exit -9) → server gone within
  1.5 s (lease pipe EOF). verified by running (2.6.4, 2/2 each = 6/6).
  lux's process-group kill would not reach the server (own pgid), but it
  does not need to: the lease ends it.
- `--standalone` does not apply to `acp` (refused; see §0) and is not
  needed. No env/config was found or needed.
- **Hazard outside lux's command**: other subcommands (`opencode models`,
  `run`, `debug config`) start or attach to the shared background service
  (`opencode serve --service`, setsid'd, survives its caller, registered in
  `$XDG_STATE_HOME/opencode/service.json`, persisted password in
  `$XDG_CONFIG_HOME/opencode/service.json`), and that service keeps the
  environment of whichever invocation started it: in this Run a first
  probe started it with the Run's own `OPENCODE_CONFIG_CONTENT`, and later
  scrubbed invocations used that config. verified by running (2.6.4, 1/1;
  stopped with `opencode service stop`). Not lux's path (lux runs `acp`);
  a workload's own `init`/shell calling `opencode run` would leave such a
  process in the container. Follow-up note only.

## 2. Steering — native `_session/steering`

Source (`packages/cli/src/acp/agent.ts`, `turn.ts`, `service.ts`):
- `initialize` result `_meta: {"steering": {"supported": true}}`
  advertises an extension request **`_session/steering`** ("Interim
  extension until ACP has native mid-turn steering"), params `{sessionId,
  prompt: ContentBlock[]}`, result `{outcome: "injected"}` or `{outcome:
  "promptRequired", reason: "noRunningTurn"}`.
- It checks `session.active()`; if the session runs, it stores the prompt
  in the session inbox with `delivery: "steer", resume: false`. Core
  promotes pending steers at the next step boundary of the running
  execution (`core/src/session/inbox.ts` `plan`), inside the same ACP turn.
- A second `session/prompt` during a turn is **refused** on 2.x: JSON-RPC
  error -32603 `Session already has an active ACP prompt: <id>`. verified by
  running (2.6.4, 1/1). (1.x joined it to the running loop; lux's 1.x
  fallback path relies on that.)

By running:
- A steer sent during a running shell tool (`sleep 6`) is read at the next
  model step, in the same turn: the turn's final reply followed the steer
  ("reply with just: BANANA" → `BANANA`), one `session/prompt` result,
  `end_turn`. verified by running (2.6.4, 3/3).
- A steer sent while the turn's final, text-only step streams is still read
  in the same turn: the agent continued after its text and appended
  `BANANA`; one result. verified by running (2.6.4, 2/2).
- A steer while idle → `{"outcome":"promptRequired","reason":"noRunningTurn"}`;
  nothing is stored, no turn starts. verified by running (2.6.4, 1/1).
- **Receipt: none.** No session/update, notification or result field says
  when a steer is consumed: live turns emit no `user_message_chunk` for it,
  `_meta` of the prompt result is `{}`. The core event that marks it
  (`session.inbox.delivered`) stays inside the private server. The turn's
  end is not a sound receipt either: (a) if the session goes idle between
  the `active()` check and the inbox write, the steer stays queued for the
  next turn (source comment in `turn.ts`), and (b) after an interrupt an
  injected, unread steer stays queued (below). So lux reports `{lands:
  next_step, receipt: false}` for 2.x.
- Interrupt with an unread steer: `session/cancel` → the prompt resolves
  `stopReason: "cancelled"`; the injected steer is **kept** in OpenCode's
  inbox (`session_inbox` row; ACP's interrupt passes no `resume`) and is
  delivered together with the next `session/prompt` (stored as a user
  message just before it; the next turn saw both). It does not start a turn
  on its own. verified by running (2.6.4, 1/1; database rows inspected).
  An **empty** `session/prompt` (`prompt: []`) after the cancel reads it:
  the reply answered the steer (`BANANA`), inbox empty afterwards.
  verified by running (2.6.4, 1/1; database inspected). Through lux's
  adapter the same "interrupt now" ran the carried steer's tool in the
  turn after the cancelled one (2.6.4, 1/1, below).

## 3. HTTP API of the private server — not reachable, not needed

- The private server listens on an ephemeral loopback port chosen by the
  child (`--port 0`); its ready line (`{"url": …}`) goes to the `acp`
  process's pipe only; its password is generated inside `acp`
  (`randomBytes(32)`) and passed only in the child's environment. lux has
  no way to learn either without a new mechanism; `acp` takes no `--server`
  or `--port`. (source + §1 process tree.)
- 1.x: lux started `opencode acp --port P --hostname 127.0.0.1` and used
  the server for `prompt_async` steers with lux-chosen message ids,
  receipts from `message.updated` parentIDs on `/event`, `GET
  /session/status` for activity, `GET /session/{id}/message` for
  compaction summaries, `POST /permission/{id}/reply` for child
  permissions. On 2.x the server has `/api/*` (v2 API, `/api/event`
  streams) but reaching it is the STOP case (a second control channel).
  Nothing in this work needs it: steering is native, compaction summaries
  and child sessions come over ACP (below).

## 4. Session updates, prompt result, child sessions

- Kinds seen on 2.x: `available_commands_update`, `session_info_update`
  (title; `_meta["opencode/retry"]`; compaction marker), `agent_message_chunk`
  (with `messageId`), `agent_thought_chunk` (source), `tool_call` (pending,
  `name`, `kind`, `rawInput`), `tool_call_update` (in_progress with
  `rawInput.command` for shell, completed with `content` and
  `rawOutput.metadata`), `usage_update` (`used`, `size`, `cost`),
  `user_message_chunk` (replay only), `compaction_update` /
  `compaction_summary_chunk` (with the client capability). verified by
  running (2.6.4, all probes).
- Shell tool: `tool_call` `name: "shell"`, `kind: "execute"`, title then
  the command; completed `rawOutput: {metadata: {status, truncated, exit}}`
  (no `rawOutput.output`; the output is in `content[].content.text`).
  verified by running (2.6.4, 5/5).
- Prompt result: `{stopReason: "end_turn"|"cancelled"|…, usage:
  {inputTokens, outputTokens, totalTokens, cachedReadTokens?,
  cachedWriteTokens?, thoughtTokens?}, _meta: {}}` — same shape as 1.x.
  verified by running (2.6.4, all probes).
- Child sessions (task/subagent tool, `name: "subagent"`):
  - Without the client capability: the child's updates of the current turn
    are projected into the parent's `session/update` stream, each with
    `_meta["opencode/child-session"] = {id, parentID, depth, title}` (tool
    call ids prefixed `<child>:`). The child's reply text arrives as a plain
    parent `agent_message_chunk` (only the `_meta` tells it apart).
    verified by running (2.6.4, 1/1).
  - With `clientCapabilities._meta["opencode/child-session-updates"]: true`:
    notifications `opencode/session/child_update` with `{rootSessionId,
    childSessionId, parentSessionId, depth, title, type: "status", status:
    created|running|completed|failed|interrupted, error?}` or `{…, type:
    "update", update: <SessionUpdate>}`; nothing of the child in the
    parent's stream. verified by running (2.6.4, 1/1).
  - Child permission asks of open children are forwarded as ordinary
    `session/request_permission` (source `translate.ts`: `PermissionAsk`
    with `child`). (UNVERIFIED by running: no child asked in the probe.)
  - 1.x had none of this on ACP; lux relays 1.x children from the bus
    (`opencode_children.go`) as `opencode.session/task/part/message/
    permission` records.

## 5. Permissions, interrupt, stop, resume, images, MCP, compaction

- Permissions: with the default policy 2.6.4 asked nothing headless, even
  for a write outside cwd (bash and `write` both ran). verified by running
  (2.6.4, 2/2). With config `permission: {bash: "ask"}`:
  `session/request_permission` with `toolCall` and options `[{optionId:
  "once", kind: "allow_once"}, {"always", allow_always}, {"reject",
  reject_once}]` — same as 1.x; lux's answer (first `allow_once`) let the
  command run. verified by running (2.6.4, 1/1). No `--auto` for `acp`.
- Interrupt: `session/cancel` → prompt resolves `cancelled` within 30 ms;
  the next `session/prompt` works. verified by running (2.6.4, 1/1).
- Stop: stdin close → exit 0 within 0.5 s, server gone (§1). verified by
  running (2.6.4, 2/2).
- Resume: a new `opencode acp` process `session/load`s a session made by an
  earlier one: replays `user_message_chunk`/`agent_message_chunk`, then the
  agent answers from it (`kumquat`). verified by running (2.6.4, 1/1).
  After moving the whole HOME to a different path (same cwd) the load and
  recall work too. verified by running (2.6.4, 1/1). The conversation is in
  `$XDG_DATA_HOME/opencode/opencode.db`. `session/load` with a different cwd
  than the session's directory fails `-32602 session … does not belong to
  cwd` (lux keeps the workdir, so fine).
- Images: an ACP `image` block (PNG, base64) is read: the agent read the
  word `MANGO` from lux's test image. verified by running (2.6.4, 1/1).
- MCP over HTTP with headers: `session/new` `mcpServers: [{type: "http",
  name, url, headers: [{name, value}]}]`; the tool was called and every
  MCP request carried the header. verified by running (2.6.4, 1/1).
  `mcpCapabilities: {http: true, sse: false}` (1.x: sse true).
- Compaction: `/compact` as the prompt text compacts (builtin command,
  `start: compaction`), prompt result `end_turn` with no usage.
  - Without the client capability: `session_info_update` with
    `_meta["opencode/compaction"] = {status: started|completed|failed,
    messageId, reason: manual|auto}` — no summary. verified by running
    (2.6.4, 1/1).
  - With `clientCapabilities.session.compaction: {}`: `compaction_update
    {compactionId, status: in_progress}`, `compaction_summary_chunk`s, then
    `compaction_update {status: completed, summary: [{type: text, text}]}`
    (failed / cancelled otherwise) — the full summary over ACP, no reason
    field. verified by running (2.6.4, 1/1). 1.19.6 with the same
    capability sends no compaction update at all (its summary streams as
    `agent_message_chunk`s). verified by running (1.19.6, 1/1).

## 6. What this means for lux

- The command lux builds today (`… acp --port P --hostname 127.0.0.1`) is
  fatal on 2.x; on 1.x lux still needs it (its whole steer/receipt/
  activity/compaction/children design reads that server).
- The command is built before `initialize`, so the version must be known
  before exec. Options (evaluated in the report): (a) the shim probes
  `opencode --version` before exec — needs a shim change, since the probe
  must run as the workload user (2.x `--version` writes
  `~/.local/share/opencode/log` and `~/.cache/opencode`; run as root it
  would leave root-owned directories in the agent's home) and be reaped by
  the shim's reaper; (b) plain `opencode acp` always and discover 1.x's
  server — 1.x then listens on 4096 if free, else a random port, or the
  user's `server.port`: not discoverable reliably; (c) the workload process
  itself asks `<cmd> --version` first (a `/bin/sh -c` prefix that then
  `exec`s the agent: same pid, user, env, cgroup) and passes lux's
  `--port/--hostname` only below 2.x. Chosen: (c), adapter-only. The
  adapter then tells 1.x from 2.x at `initialize` (`agentInfo.version`
  major ≥ 2).
- On 2.x lux steers with `_session/steering` (lands next_step, no receipt),
  falls back to the next turn on `promptRequired`, never sends a second
  `session/prompt` mid-turn, has no bus (activity from its own turns),
  reads compaction summaries from `compaction_update`, and relays child
  sessions from `opencode/session/child_update`.

## 7. Through lux's adapter (after the change), real binaries

A scratch Go test (`/workspace/out/probes/real_opencode_test.go.txt`, copied
into `internal/adapter/` only to run, not committed) ran lux's `opencode`
adapter exactly as the shim does (its `Command`, its own process group,
isolated HOME) against the real binaries:

| Scenario | 2.6.4 | 1.19.6 |
| --- | --- | --- |
| start (version switch) | `acp` without flags; `v2`, no bus, session id | `acp --port … --hostname 127.0.0.1`; bus connected |
| steer during `sleep 12` | tools FIRST → STEER → SECOND, 1 turn end, `accepted next_step receipt=false` | same order, 1 turn end, `receipt=true` + `consumed` |
| steer, then interrupt (no text) | carried steer's tool ran in the next turn; 2 turn ends; idle; nothing failed | carried, `consumed carry-1` between the ends |
| `/compact` | one `lux.compacted`, summary contains the word, `trigger ""` | one, `trigger manual`, summary |
| stop (stdin close) | exit 0 in 10 ms | exit 0 in 63 ms |
| resume (new process, `session/load`) | same session, recalls the word, no old compaction re-reported | same |
| image steered mid-turn | read (`TULIP`), `receipt=false` | (not run) |
| subagent | 4 `acp.opencode/session/child_update` events (created, running, update, completed) | (1.x: bus relay, unchanged) |

verified by running (1/1 each). No opencode process left afterwards.
