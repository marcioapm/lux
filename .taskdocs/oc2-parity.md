# OpenCode 2.6.4 vs 1.x through lux (`workload.adapter: opencode`)

1.x column: lux's existing behaviour (docs/adapters.md), re-checked through
the changed adapter against real 1.19.6 (one run each, scratch test, see
oc2-findings.md §7). 2.x column: 2.6.4, after this branch.

✅ verified (by running lux's adapter against the real CLI, plus lux-fake
tests) · ⚠️ partial · ❌ not possible (evidence) · 🔧 lux gap (size)

| Capability | 1.x (1.19.6) | 2.x (2.6.4) | Evidence / notes |
| --- | --- | --- | --- |
| Run starts | ✅ `acp --port P --hostname 127.0.0.1` | ✅ `acp` (was ❌: exit 1 on `--port`) | Version switch in the command (`/bin/sh -c`, `--version`, `exec`). Real 2.6.4 + 1.19.6; `TestOpenCodeCommand`, `TestOpenCode2Starts`. |
| Session id | ✅ | ✅ | `session/new` sessionId; `TestOpenCode2Starts`; real. |
| Steer lands next step | ✅ | ✅ | `_session/steering`; real 2.6.4: FIRST → STEER → SECOND, 1 turn end (3/3 raw probes + 1 through lux); `TestOpenCode2SteerJoinsTheTurn`, `TestOpenCode2CapturedSteer`. |
| Steer in the final step | ✅ (same turn) | ✅ (same turn) | 2/2 raw probes; lux-fake `test_steer_in_the_final_step` covers opencode2-fake. |
| Steer receipt (`lux.input.consumed`) | ✅ (bus `message.updated` parentID) | ❌ | Nothing on ACP marks a steer read (no update, result `_meta {}`); the inbox-delivered event stays inside the private server, whose port and password lux is never told. Getting it = a second control channel (STOP a). `receipt=false` reported truthfully per input. |
| Steer joins turn (one turn end) | ✅ | ✅ | real + lux-fake. |
| Input when idle / turn just ended | ✅ | ✅ | `promptRequired` → next turn; `injected` after lux saw the end → immediate empty prompt reads it. `TestOpenCode2SteerPromptRequiredGoesToTheNextTurn`, `…InjectedAsTheTurnEndsIsRead`, `…InputWhenIdleStartsATurn`. |
| Interrupt keeps unread steers | ✅ (resent via `prompt_async`, consumed once) | ✅ (OpenCode keeps them; lux starts the next turn with an empty prompt, or the interrupting input carries them) | real 2.6.4 through lux 1/1; raw probe + DB 2/2; `TestOpenCode2InterruptReadsTheUnreadSteer`, `…InterruptingInputCarriesTheSteer`. No receipt on 2.x. |
| Interrupt (`session/cancel`) | ✅ | ✅ | `stopReason: cancelled` in ~30 ms; real. |
| Stop (stdin close) | ✅ | ✅ | exit 0 in 10 ms; private server gone ≤1.5 s also on SIGTERM/SIGKILL (6/6). No background service involved. |
| Resume same session | ✅ | ✅ | `session/load` in a new process, recall OK; real through lux. |
| Resume after move (other HOME path) | ✅ | ✅ | raw probe: whole HOME moved, load + recall OK (1/1); data in `$XDG_DATA_HOME/opencode/opencode.db` (state path unchanged). Cross-host via lux: ⚠️ needs the privileged harness (`test_stop_resume_elsewhere_and_remember[opencode2-real]`). |
| Images | ✅ (steer as `prompt_async` file parts) | ✅ (ACP `image` blocks, also mid-turn) | real 2.6.4: idle (MANGO) and mid-turn via lux (TULIP). |
| MCP over HTTP with headers | ✅ | ✅ | raw probe: tool called, header on every request (1/1). Through lux: same `session/new` params (`TestACPHandshakeMCP`); `mcpCapabilities.sse` false on 2.x (lux sends only http). |
| Compaction reported | ✅ (bus `session.compacted`) | ✅ (`compaction_update` completed) | real through lux: one `lux.compacted`. `TestOpenCode2CompactionSummary`, `…CapturedCompaction`. |
| Compaction summary | ✅ | ✅ | summary text in the update itself; real through lux contained the word. |
| Compaction trigger | ✅ (`manual`/`auto`/`overflow`) | ⚠️ `""` | `compaction_update` carries no reason. 2.x puts the reason only in its non-standard `_meta["opencode/compaction"]` marker, which it sends *instead of* `compaction_update` to clients that do not ask for the standard updates — so one connection gets either the summary or the reason. 🔧 small option: ask for neither and read the summary elsewhere — not possible without the server. Left as `""` (the field allows it). |
| Old compactions not re-reported on resume | ✅ | ✅ | `TestOpenCode2ResumeReportsNoOldCompaction` (lux-fake replays as 2.x's `replay.ts`); real resume reported none. |
| Child sessions | ✅ (`opencode.*` records from the bus) | ⚠️ relayed as `acp.opencode/session/child_update` events (created/running/update/completed), not as `opencode.*` records | real 2.6.4 through lux (1/1). The console's subagent view reads `opencode.*`. 🔧 medium: map child_update → `opencode.session/task/part/message` (needs care: no callID/model in status events). Follow-up. |
| Child permissions | ✅ (answered over HTTP) | ✅ by source (forwarded as `session/request_permission`, answered like the Run's) | Not seen by running (no child asked with the default policy). |
| Permissions (Run's session) | ✅ | ✅ | same options (`once`/`always`/`reject`); lux picks `allow_once`; real with `permission: {bash: ask}`. Default 2.x policy asked nothing headless. |
| Usage | ✅ | ✅ | prompt result `usage` (input/output/total/cached) passed through in `acp.turn_end`; `usage_update` relayed. |
| Activity idle/busy source | ✅ lux's turns + OpenCode's bus `session.status` (loops started over HTTP too) | ⚠️ lux's turns only | No bus on 2.x (private server). A loop a client starts on 2.x's server is impossible anyway: no one else knows its port/password. A background shell/subagent that outlives the turn could wake the session without a lux turn: not shown busy (OpenCode's ACP follows it in the background, `acp/turn.ts` handoff). Follow-up. |
| `steer: {lands, receipt}` on GET run | ✅ `next_step`, `true` | ⚠️ advertised `true` (static per adapter, decided before the agent starts); each input's accepted record says `false` | Changing it per version needs the runner to learn the version (a runner↔luxd protocol change: STOP a). Spec doc string now names OpenCode 2.x. |
