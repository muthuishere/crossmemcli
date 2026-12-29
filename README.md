# crossmem

[![Go Reference](https://pkg.go.dev/badge/github.com/muthuishere/crossmemcli.svg)](https://pkg.go.dev/github.com/muthuishere/crossmemcli)

crossmem does two things:

1. **Refer to past context.** Carry a session to the next agent and resume: `crossmem load . --limit 1`
2. **Export your data for training.** Filtered training pairs from every agent you use: `crossmem export . --format chat`

`crossmem` reads the session stores Claude Code, Codex, Devin, Copilot (VS Code and CLI), Antigravity (agy), OpenCode, Grok, Kimi Code and the Gemini CLI already keep on your disk. Local reads only, no telemetry.

**Docs: [muthuishere.github.io/crossmemcli](https://muthuishere.github.io/crossmemcli/)** — [install](https://muthuishere.github.io/crossmemcli/install) · [quickstart](https://muthuishere.github.io/crossmemcli/quickstart) · [export](https://muthuishere.github.io/crossmemcli/export) · [CLI reference](https://muthuishere.github.io/crossmemcli/cli) · [tools & stores](https://muthuishere.github.io/crossmemcli/stores) · [the agent skill](https://muthuishere.github.io/crossmemcli/skill) · [how it works](https://muthuishere.github.io/crossmemcli/architecture) · [troubleshooting](https://muthuishere.github.io/crossmemcli/troubleshooting) · for agents: [llms.txt](https://muthuishere.github.io/crossmemcli/llms.txt)

## Install

```sh
brew install muthuishere/tap/crossmem
npm install -g @muthuishere/crossmem
go install github.com/muthuishere/crossmemcli/cmd/crossmem@latest
```

Installing the CLI installs the bundled `crossmem-loader` skill into `~/.claude/skills` and `~/.agents/skills` — that skill is how an agent knows crossmem exists. npm does it in `postinstall`, every other channel on the first command after an install or upgrade. Escape hatches: `crossmem install --skills --agents`, `crossmem uninstall --skills --agents`, `CROSSMEM_NO_SKILL_INSTALL=1`.

## Use

```sh
crossmem list . --limit 5            # this folder's recent sessions, all tools
crossmem load --session <ref> --full # load the one you picked
crossmem update .                    # write a committable .crossmem/
crossmem scan                        # which stores were found
crossmem help <command>
```

`list` shows each session's first and last question — what it was about, and where it stopped. Sessions match a folder by the real working directory in the transcript, including the repo's other git worktrees (`--no-worktrees` opts out). Your own live session is excluded unless you pass `--include-current`.

`update` writes `.crossmem/{context.md,guardrails.md,sessions.json,sources.json}` and is idempotent — no timestamps, unchanged files untouched, so re-running makes no diff.

Repo instruction files (`AGENTS.md`, `CLAUDE.md`, `.agents/AGENTS.md`, `.claude/CLAUDE.md`) are **authoritative**; transcripts are **context only**. Credential files, auth DBs, `*.env` and `vault/` are never read — including in `sync` dumps.

`export` writes one `qa.jsonl` of every question, answer and the tools in between, with no agent name, no model name and no tokens; `import` reads it back. For fine-tuning, `--format chat` writes `train.jsonl`, one question and answer per line. Filters work with both formats:

```sh
crossmem export --format chat --out ~/conversations --since 2026-06-01 --exclude '^Reply with exactly' --min-chars 20 --replace 'jane doe|jane=>USER'
```

For a daily sync, `--incremental` exports only the sessions active since the last successful run and merges them into the `qa.jsonl` already there, without repeating a pair. `--slim` leaves out the messages and does not read tool output, and `--since` takes a day, an RFC 3339 time or an age:

```sh
crossmem export --slim --incremental --out ~/qa
crossmem export --since 7d --out ~/this-week
```

`--replace` (or `--replace-file`) rewrites names and paths everywhere in the output. Secrets are not detected for you, so review the file before you share it.

## Search

```sh
crossmem search --global rate limit                                    # every word must match
crossmem search --global --query "rate limit" --query "oauth refresh"  # several questions, one pass
```

With `--query`, `--json` prints `[{"query": "...", "hits": [...]}]`; a plain query still prints an array of hits.

## Search cache

A search keeps each session's questions and answers, so the next one reads only what changed. It never changes what a search returns.

```sh
crossmem cache                                 # where it is, how large
crossmem cache clear                           # delete it
crossmem search --no-cache "rate limit"        # one search without it
crossmem config set cache.enabled false        # always without it
crossmem config set cache.maxMB 512            # bound its size (default 1024)
```

It holds conversation text, in files only you can read (0600 in a 0700 folder under your user cache folder), and is never exported or synced. A session in which search would hide a key, token or password is not stored and is read again each time. Text those patterns do not recognise is stored as it is. See [ADR 5](docs/adr/5-search-cache.md).

In the library: `Options.NoCache`, `SearchOptions.NoCache`, `Client.CacheInfo()`, `Client.ClearCache(ctx)`.

## Memory

All crossmem processes together stay within a share of physical RAM: 10% on machines up to 16 GB, 5% above.

- transcripts are read line by line, and tool output is dropped as it is read;
- one heavy command (search, export, list, load, update) runs at a time per user. The others wait for it, say so on stderr, and stop on Ctrl-C. The lock is released however its holder exits;
- a line longer than the limit (32 MiB at most, less on small machines) is skipped, and stderr says how many were.

The share is set in the config file, and `crossmem config` shows what is in effect:

```sh
crossmem config                          # shows the share in effect
crossmem config set memory.percent 10    # writes {"memory":{"percent":10}} to the config file
```

Without a setting the share follows the machine; a value you set always wins. 1 to 20 is accepted. An out-of-range value is clamped and a non-number falls back to the default, both with a note on stderr. When processes are configured differently they share the lowest total among those running or waiting as a command starts. `CROSSMEM_MEMORY_BUDGET=500M` lowers it for one process (and so for those sharing with it); it cannot raise it.

| RAM | default | one global search of a 24 GB store |
|---|---|---|
| 8 GB | 10% | 28 s. At 5% it took 38 s and skipped 3 lines over 8 MiB |
| 16 GB | 10% | 24 s; 28 s at 5% |
| 48 GB | 5% | 22 s; 26 s at 3%, 21 s at 10%, 20 s at 15% |

The 8 and 16 GB rows were simulated with `CROSSMEM_MEMORY_BUDGET` on an 18-core, 48 GB machine, so a real machine with fewer cores will be slower. Above about 3% of 48 GB all 8 workers already run; a higher share only lets more large transcripts be read side by side, and peak memory of one search stayed under 0.5 GB in every run.

### Using the library

The library is bounded by the same gate as the CLI: every call that reads sessions takes it, so clients in your process, other processes and the `crossmem` command run one at a time and share one budget.

```go
c, err := crossmem.New(crossmem.Options{MemoryPercent: 3, Notice: os.Stderr})
limit := c.MemoryLimit()                  // Percent, Set, Total bytes, Note
debug.SetMemoryLimit(c.HeapLimit())       // optional, and yours to decide: it is process-wide
hits, err := c.Search(ctx, crossmem.SearchOptions{Query: "rate limit"}) // cancel ctx to stop waiting
```

`MemoryPercent` is clamped to 1 to 20; zero, NaN or a negative value leaves the user's config file, else the default for the machine. The user's file limit still applies when you pass your own `Config`, and the lower value wins. Calls wait for as long as another holds the gate, so give them a context with a deadline. Package-level functions such as `ExportConversations` follow the user's config only and cannot be canceled. A `Notice` or `Debug` writer must not call back into the library: it may be called while the gate is held.

## As a Go library

Export and import are methods too, under the client's stores and memory limit, and stop when the context is done:

```go
res, err := c.Export(ctx, crossmem.ConvExportOptions{Out: "qa", Slim: true, Incremental: true})
imp, err := c.Import(ctx, crossmem.ConvImportOptions{In: "qa", Out: "merged", Merge: true})
// Or receive pairs one by one, without a file:
_, err = c.ExportPairs(ctx, crossmem.ConvExportOptions{Since: "7d"}, func(p crossmem.QARecord) error { return nil })
```

`ExportPairs` holds the gate until it returns, so the callback should be quick and must not call a method that reads sessions (that returns `ErrInCallback` on the same goroutine, and waits forever from another).

```go
c, _ := crossmem.New(crossmem.Options{})          // no process-global state
sessions, _ := c.List(ctx, crossmem.ListOptions{CWD: root, Limit: 5})
md, _ := c.Load(ctx, sessions[0].Ref, crossmem.LoadFull)
```

Semver from v0.2.0; `Session`, `Store`, `QARecord`, `Transcript` and `Event` JSON names are frozen. [ADR 3](docs/adr/3-public-library-api.md) · `go run ./examples/list <folder>`.

## Config

`crossmem config` prints, per store, the paths searched on this machine and which exist. Override them in `~/.config/crossmemcli/config.json` (or `$CROSSMEM_CONFIG`; `--init` writes a starter):

```json
{
  "defaults": { "mode": "full", "limit": 10 },
  "stores": { "devin:sqlite-sessions": "D:/agents/devin/cli/sessions.db" },
  "extraStores": { "opencode": "~/other/opencode/opencode*.db" }
}
```

`stores` replaces a store's locations, `extraStores` adds to them. Keys are `provider:kind` or a bare `provider`. `~`, `%VAR%`, `$VAR` and globs expand; a path whose variable is unset is skipped, so one config works on several machines. `$CLAUDE_CONFIG_DIR`, `$CODEX_HOME`, `$DEVIN_HOME` and `$DEVIN_DB_PATH` win over the defaults. Full store table: [stores & config](https://muthuishere.github.io/crossmemcli/stores).

## Develop

```sh
task ci                  # test + vet + build + smoke
task release -- 0.2.2    # version, tag, push — GitHub release, Homebrew and npm follow
```

Debugging: `CROSSMEM_DEBUG=1`, `CROSSMEM_LOG=/tmp/crossmem.log` (command flow only, never transcript contents). Release details: [docs/releasing.md](docs/releasing.md). Docs site: `site/` (Astro, `npm run dev`).
