# ADR: Session Sources for Grok, Kimi, Gemini and Antigravity, and Incremental Export

- Status: accepted
- Date: 2026-12-05

## Decision

1. **Four more providers ship, each verified against a real install on this machine** (rule 6 of ADR 1): `grok` (2,049 sessions), `antigravity` (561), `kimi` (28), `gemini` (5).
2. **They share one shape, `sessionSource`** (`pkg/crossmem/sources.go`): `list`, `load` by id, and `events`. Refs are `<provider>:<id>`. Preview, first/last question and export are derived from `events`, so none of the existing provider switches grew a case per tool.
3. **Store definitions name the sessions subfolder, never the tool home.** `~/.grok` holds `auth.json`; `~/.kimi-code` holds `oauth/` and `credentials/`; `~/Library/Application Support/Antigravity` holds only a credential file. `scan` and `sync` walk store roots, so the root must not contain them.
4. **`export --slim`** writes `sessionId, folder, q, a, time` with no `messages` key, and asks every reader for text only (byte-prefix skips for JSONL tool lines, SQL filters for Devin and OpenCode). On 30 real Claude sessions: 25.5 MB to 0.67 MB, same pairs.
5. **`export --since` / `--incremental`** keep sessions modified at or after the cutoff, export them whole, and **merge** into the existing `qa.jsonl` by `qaKey` (sessionId + time + q). `--incremental` reads and advances `<out>/export-state.json`. Cutoffs filter sessions, not turns: several stores have no reliable per-turn time, and dedupe by key is what keeps old turns out.
6. **Turn times must be stable across runs**, or the merge duplicates a growing session. Readers now use each store's own time (OpenCode `message.time_created`, Devin `message_nodes.created_at`, Copilot CLI `turns.timestamp`, Kimi `time`, Gemini `timestamp`, Grok rewind points, Antigravity step metadata). An untimed turn takes the previous turn's time or the session start (`Session.created`), never the modified time.

## What each store is, as found on disk

| Provider | Layout | Notes |
| --- | --- | --- |
| grok | `~/.grok/sessions/<%2F-encoded cwd>/<id>/` with `summary.json`, `chat_history.jsonl`, `rewind_points.jsonl` | User text is wrapped in `<user_query>`; `<user_info>` and `synthetic_reason` turns are harness. Lines carry no time; `rewind_points` maps `prompt_index` to `created_at`. |
| kimi | `~/.kimi-code/sessions/wd_<name>_<hash>/session_<uuid>/` with `state.json` and `agents/main/wire.jsonl` | `context.append_message` (only `origin.kind == "user"`) plus `context.append_loop_event` (`content.part` text/think, `tool.call`, `tool.result`). `agent.message.appended` mirrors the same turns and is ignored. `state.json` exists in two versions. Subagent wire files are not read. |
| gemini | `~/.gemini/tmp/<project>/chats/session-*.jsonl` (older: `.json`), folder in `.project_root` or `~/.gemini/projects.json` | A journal: messages are re-appended under the same id as they update; the last copy wins. `tokens` and `model` are dropped. |
| antigravity | `~/.gemini/antigravity-cli/conversation_summaries.db`, steps in `conversations/<id>.db` | Step payloads are undocumented protobuf. Text comes from `conversations_fts_content` (c13 user bodies, c14 agent bodies, cut by the c8/c9 `[step, byteOffset]` lists). Step time is the Timestamp in field 1 of each step's metadata. |

## Known limits

- **Antigravity has no tool calls.** Only the user and agent text the CLI indexed for search is exported. The index also clips very long steps, so the odd question starts mid-word. 1,585 conversations have summaries; the 561 with indexed text are listed, and the rest have nothing to export.
- **Compacted Grok sessions** (4 of 2,049 here) keep only the turns after the compaction in `chat_history.jsonl`, plus Grok's summary of the earlier ones. The earlier turns are not reconstructed from `compaction_requests/`.
- **Not session stores** (checked, nothing to add): Devin `cli/transcripts/*.json` are ATIF exports of sessions already in `sessions.db`; Codex `logs_2.sqlite` is a single `logs` table; OpenCode `tool-output/` and `snapshot/` are spilled tool output and git snapshots. OpenCode's `opencode.db`, `opencode-dev.db` and `opencode-local.db` were already all read.

## Source files

- `pkg/crossmem/sources.go`, `grok.go`, `kimi.go`, `gemini.go`, `antigravity.go`
- `pkg/crossmem/convexport.go` (`Slim`, `Since`, `Incremental`, `ParseSince`), `transcript.go` (`textOnly`, stable fallback time)
- Tests: `pkg/crossmem/sources_test.go`
