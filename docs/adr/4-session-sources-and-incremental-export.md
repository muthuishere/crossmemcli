# ADR: Grok, Kimi and Gemini, one Antigravity reader, slim and incremental export

- Status: accepted
- Date: 2026-12-29

## Providers

1. `grok`, `kimi` and `gemini` share one shape, `sessionSource` (`pkg/crossmem/sources.go`): list, load by id, and stream events. Preview, questions, search and export derive from the events. Refs are `<provider>:<id>`.
2. Store definitions name the sessions folder, never the tool home, which holds credentials.
3. Antigravity CLI is one store, so it has one reader, `agy`; `antigravity` is accepted as another name in `--provider` and in refs. It reads the step payloads, which hold the full text, and falls back to the CLI's search index (`conversations_fts_content`) for a conversation with none there.
4. Every reader streams with the bounded line reader and runs under the gate. Gemini's journal (last copy of a message wins) is read twice so that only out-of-order messages are held; its older whole-document form is decoded one message at a time.

## Slim

`--slim` writes `sessionId, folder, q, a, time` and skips tool traffic before decoding where the store allows. Tool activity does not start a turn of its own.

## Turn times

A turn the store does not stamp takes the time of the turn before it, else the session's start where recorded, else its modified time. Devin, OpenCode and Copilot CLI turns now carry the store's own times. This changes the `time` of such turns compared with v0.5.0, and so what `--since` keeps for them.

## --since and --incremental

- `--since` alone filters pairs by time and replaces the output file, as before. It takes a day (`YYYY-MM-DD`, UTC, inclusive), an RFC 3339 time, or an age (`24h`, `7d`).
- `--incremental` selects sessions modified since the last successful run (less ten minutes), exports them whole and merges them into `qa.jsonl`. With it, `--since` sets where to resume from and filters no pairs. It refuses `--limit`, `--until` and `--format chat`, which would leave sessions behind for good.
- The merge treats session, time and question as a pair's identity. A new copy replaces the line unless it holds less text, and lines the run did not produce stay: history that a tool has compacted or deleted is kept. Among copies in one run the longest wins.
- Two looser matches, only for lines with no exact one: Copilot in VS Code stamps no turns (same question), and Antigravity's search index clips questions (same time).
- The merge streams both files and writes through a temp file. The state file, `<out>/export-state.json`, is written last, and not at all when a store or session could not be read. A killed run loses nothing.

## Known limits

- A conversation a newly added reader finds, but that has not changed since the last run, is picked up only by a full run: delete `export-state.json` once.
- An export without `--incremental` writes what the stores hold, repeated turns included.
