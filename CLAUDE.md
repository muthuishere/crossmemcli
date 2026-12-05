# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

`crossmem` is a local-first CLI that makes agent context portable. It discovers the on-disk session stores of local agent tools (Claude Code, Codex, Devin (CLI and desktop), Copilot (VS Code and CLI), OpenCode, Grok, Kimi Code, the Gemini CLI, the Antigravity CLI), lists sessions, and emits a clean Markdown **context bundle** that a different agent session can load. It sends no telemetry; everything is local reads.

## Commands

Tasks live in `Taskfile.yml` (Taskfile v3):

- `task build` — `go build -o bin/crossmem ./cmd/crossmem`
- `task test` — `go test ./...`
- `task lint` — `go vet ./...`
- `task ci` — test + vet + build + `--version`/`--help` smoke check (mirrors `.github/workflows/ci.yml`)
- `task snapshot` / `task release:dry-run` — local multi-platform build via GoReleaser

Run a single test: `go test ./pkg/crossmem -run TestName`. Library tests live in `pkg/crossmem/*_test.go` (`client_test.go` builds isolated `Client`s over SQLite/JSONL fixtures — prefer it to env-driven tests); CLI tests in `internal/app`. `go run ./examples/list <folder>` exercises the library against this machine's real stores.

Debug a run locally (no transcript contents are logged):
```sh
CROSSMEM_DEBUG=1 crossmem scan
CROSSMEM_LOG=/tmp/crossmem.log crossmem load . --limit 5
```

## Architecture

Thin entrypoint → command dispatch → providers core.

- `cmd/crossmem/main.go` — calls `app.Run(args, stdout, stderr)`. All logic is in packages so it's testable; `main` only wires stdio and exit codes.
- `internal/app` — CLI surface. `app.go` holds the hand-rolled command dispatch (no cobra), the embedded help text constants, and flag parsing per subcommand via `flag.FlagSet`. `extractPositionalFolder` lets a folder arg appear anywhere among flags (e.g. `load --limit 5 .`). Commands: `scan`, `list`/`sessions`, `load`/`context`, `update`, `guardrails`, `export`, `import`, `sync`, `config`, `install`/`uninstall --skills`.
- `pkg/crossmem` — the engine, and a public Go library ([ADR 3](docs/adr/3-public-library-api.md)). This is where almost all real work happens. `client.go` is the embedding API: `New(Options)` → `List`/`Load`/`Transcript`/`Guardrails`/`Scan`. **No process-global state** — config, current-session ids, and the debug writer live on the `Client`; every stateful function is a method on `*Client`. The package-level functions the CLI calls (`ListSessions`, `BuildContext`, …) are thin wrappers in `default.go` over a lazily-built default client, the only process-wide state left; `ResetConfig` drops it for tests. Public methods bind a per-call `ctx` via `c.with(ctx)` and long loops check `c.canceled()`. `convexport.go` / `transcript.go` are `export`/`import`: one `qa.jsonl` of full Q&A plus tools/results (`sessionId`, `folder`, `q`, `a`, `time`, `messages`) with no agent, model, or token fields. `--slim` omits `messages` and passes `textOnly` down to every reader so tool output is never decoded; `--since` / `--incremental` (state in `<out>/export-state.json`) filter sessions by modified time and merge into the existing file by `qaKey` (sessionId+time+q). That merge only stays duplicate-free because turn times are stable: readers use the store's own per-turn time, and an untimed turn inherits the previous turn's time or `Session.created`, never the moving modified time. `dump.go` (`ExportDump`/`ImportDump`/`SyncDump`) is only used by `sync` to rclone original stores.
- Skill install is **automatic**: `ensureSkillsInstalled` (`internal/app/autoskill.go`) runs at the top of `app.Run` for every command but `install`/`uninstall`, and installs the bundled skill into `~/.claude/skills` **and** `~/.agents/skills` unless the stamp at `~/.config/crossmemcli/skills.stamp` already matches a fingerprint of the embedded skill tree plus `version.Version`. `uninstall --skills` writes `disabled` into the stamp so a removed skill stays removed; `CROSSMEM_NO_SKILL_INSTALL=1` turns it off (the app tests set it in `TestMain`, since `Run` would otherwise write to the developer's real home). npm gets the same effect at install time through `npm/bin/postinstall.js`, which resolves the platform binary via `npm/bin/resolve.js` and always exits 0.
- `pkg/skillinstall` — installs any agent skill directory from an `fs.FS` into `~/.claude/skills` and optionally `~/.agents/skills`, atomically (temp dir → rename). Rejects skill names that are not a single path segment, because it `RemoveAll`s `<dir>/<name>`.
- `skills/` — the **only** copy of the bundled `crossmem-loader` skill: embedded by `skills/skills.go` (`skills.FS`) for `crossmem install --skills`, and at the top level where skill registries look.
- `internal/diag` — env-gated debug logging (`CROSSMEM_DEBUG`, `CROSSMEM_LOG`) for the CLI entrypoint only; the library logs through `Options.Debug`. Never logs transcript contents.
- `internal/version` — `Version`/`Commit`/`Date` set at build time via GoReleaser `-ldflags -X`.

### How providers work (the core model)

Every supported tool's stores are declared once in `paths.go` `storeDefinitions` (provider, kind, **path candidates**, primary, note). Two fundamentally different store shapes are unified into `Session`/`Store`:

1. **JSONL-on-disk** (Claude, Codex, Copilot in VS Code) — `listJSONL` walks each root from `providerRoots` for `*.jsonl`. Roots are `providerRoot{Provider, Path}` values: the provider **travels with the root**, because two providers can share a directory shape. Workspace comes from path structure (`inferWorkspace` — Claude encodes the cwd as a `-`-delimited dir name; every VS Code fork records it in `workspaceStorage/<id>/workspace.json`), and a title is sniffed from the head of the file (`readJSONLMeta`, provider-specific keys). The VS Code chat store is a journal (`kind:0` snapshot + `kind:2` append lines); `extractCopilot` reconstructs turns from `requests[].message.text` + `response[].value`.
2. **SQLite** (Devin, OpenCode, Copilot CLI) — `listDevin`/`listOpenCode`/`listCopilotCLI` open the DB read-only and query directly. With a folder filter they must **not** `LIMIT` in SQL — the folder is matched in Go (`sameOrChild`, case-folded on Windows), so rows stream newest-first until `limit` matches (`listQuery`). OpenCode subagent sessions (`parent_id` set) are hidden by default and surfaced as `Session.Children`; `ListOptions.IncludeSubagents` / `list --subagents` lists them with `Session.Parent`. Devin uses one `sessions.db` for every session (CLI and desktop alike — the desktop drives the CLI through an ACP connector); OpenCode uses `~/.local/share/opencode/opencode*.db` (`session`/`message`/`part` tables, `session.directory` = cwd); the GitHub Copilot **CLI** (distinct from the VS Code Copilot JSONL store) uses `~/.copilot/session-store.db` (`sessions.cwd` + a denormalized `turns` table). Each exposes sessions via a `Ref` (`devin:<id>` / `opencode:<id>` / `copilot-cli:<id>`) that `resolveRef` routes on. For a file Ref, the provider comes from the client's own store roots first (`providerForPath`), so every Ref `List` returns loads — including stores relocated by `$CLAUDE_CONFIG_DIR` or a config override. The sibling `auth.json` / `auth.db` / credential tables are never read.
3. **Session sources** (Grok, Kimi Code, Gemini CLI, Antigravity CLI) — each is one `sessionSource` in `sources.go` (`list` / `load` / `events`), in `grok.go`, `kimi.go`, `gemini.go`, `antigravity.go`. Refs are always `<provider>:<id>` (`sourceForRef`), and preview, first/last question and export are all derived from `events`, so a new store of this kind touches no switch. Directory stores list through `listDirSessions` (one metadata file per session, read concurrently). Store definitions point at the session subfolder only (`~/.grok/sessions`, `~/.kimi-code/sessions`, `~/.gemini/tmp`), never the tool home, because `auth.json` / `oauth` / `credentials` sit beside them. Format facts: Grok unwraps `<user_query>`, drops `synthetic_reason` turns, takes prompt times from `rewind_points.jsonl`, and a compacted session holds only post-compaction turns plus Grok's summary. Kimi reads only the `context.append_*` family of `wire.jsonl` (`agent.message.appended` mirrors it) and only `origin.kind == "user"` is a question; `state.json` has a v1 (workDir, ISO) and v2 (cwd, epoch ms) shape. Gemini chat files are journals where the last copy of a message id wins. Antigravity text comes from the `conversations_fts_content` index cut by its `[step, byteOffset]` lists, so it has **no tool calls**; step times are the protobuf Timestamp in field 1 of each step's metadata in `conversations/<id>.db`. See [ADR 4](docs/adr/4-session-sources-and-incremental-export.md).

### Cross-platform path resolution (paths.go + config.go)

The reasoning, the verification evidence, and the rules for adding a provider live in [`docs/adr/1-cross-platform-store-resolution.md`](docs/adr/1-cross-platform-store-resolution.md). Read it before adding a store or claiming support for a tool.

Never hardcode a store path at a call site — go through `storePath(provider, kind)` (best single existing location), `storePaths(...)` (all existing locations; globs expanded), or `providerRoots(...)`. Each definition lists every OS-specific candidate in one slice, built from the `appDataRoots(app)` / `vscodeUserRoots(app)` helpers rather than written out per platform. `expandPath` resolves `~`, `%VAR%`, `$VAR`/`${VAR}` and returns `""` when a referenced env var is unset, which is how a Windows-only candidate drops out on macOS **without any `runtime.GOOS` branching**. Two facts worth keeping: Devin's Windows store is under `%APPDATA%\devin\cli` (changed from the retired `%APPDATA%\Cognition\cli`), `$DEVIN_HOME` / `$DEVIN_DB_PATH` relocate it, and `$CLAUDE_CONFIG_DIR` / `$CODEX_HOME` are listed *first* for their providers so a relocated config dir wins over the default. See [ADR 2](docs/adr/2-devin-single-sessions-db.md).

`config.go` layers user overrides from `~/.config/crossmemcli/config.json` (or `$CROSSMEM_CONFIG`) on top: `stores` replaces a store's candidates, `extraStores` appends. Keys are `provider:kind`, or a bare `provider` which resolves only to the definition marked `Primary` — so overriding `devin` cannot repoint `devin:cli-logs` at a database file. Unknown keys are a load error: `New` returns it, `crossmem config` surfaces it, and the CLI's default client logs it and runs on the built-ins. The config is held by the `Client`, not cached process-wide; tests either build a `Client` with an explicit `Config` or repoint `$CROSSMEM_CONFIG` and call `resetConfig`.

### VS Code chat (`copilot`)

Copilot in VS Code is the only remaining consumer of the VS Code chat store.
It stores chat in `workspaceStorage/<id>/chatSessions/*.jsonl` (and
`GitHub.copilot-chat/transcripts/`), the VS Code journal format. A `devin-gui`
provider existed for the Devin desktop app when it was believed to be a VS Code
fork with its own chat store; verified against a real install, the desktop
drives the Devin CLI through an ACP connector and every session lands in the
CLI's single `sessions.db`, so `devin-gui` and the encrypted Cascade store were
removed ([ADR 2](docs/adr/2-devin-single-sessions-db.md)). Devin is now one
provider.

Anything shared by forks keys off the **path shape**, not the provider name: `isWorkspaceStoragePath` gates the chat-only filter and workspace resolution. Anything about the transcript *format* keys off `isVSCodeChat(provider)`. Adding another fork (Cursor, VSCodium) is one `storeDefinition` using `vscodeUserRoots("<DataFolder>")` plus a case in `inferProvider`; don't special-case `"copilot"` by name in new code.

Windows path shapes also matter inside the JSONL providers: compare paths through `pathsEqual`/`normalizeCase` (case-folded on Windows), match store-relative segments on `filepath.ToSlash(path)`, and decode Claude's encoded project dir via `decodeClaudeDir` (`C--Users-m-repo` → `C:\Users\m\repo`). VS Code writes Windows folders as `file:///c%3A/...`, whose leading slash `readCopilotFolder` strips.

`ListSessions` merges both, sorts by mtime desc, applies `--limit`. CWD/folder filtering (`filterByCWD` / `matchesAnyFolder` / `sameOrChild`) matches a session's workspace against the target folder. That target is a **set** of folders, not one: `relatedFolders` (`worktree.go`) adds every other checkout of the same git repository — the main worktree and its siblings — because an agent working in a worktree still wants the context recorded in the main repo. It reads git's own files (`.git` file → `worktrees/<name>/gitdir`, `commondir`), never shells out to git, so it works with no git on PATH and on every OS. `ListOptions.SkipLinkedWorktrees` / `--no-worktrees` confines matching to the folder itself.

`BuildContext` (in `context.go`) is what `load`/`update` produce: a header, the **guardrails block**, then a bounded preview (`maxPreviewChars`) per session.

### Two concepts that drive the design

- **Guardrails vs. history.** `guardrails.go` finds repo instruction files (`AGENTS.md`, `CLAUDE.md`, `.agents/AGENTS.md`, `.claude/CLAUDE.md`) and marks them as *authoritative instructions*, while session transcripts are *context only*. This distinction is intentional and stated in the bundle output and in `AGENTS.md` — preserve it.
- **Read-safety.** This tool reads other tools' private stores, so it must never touch secrets. Per `AGENTS.md`: do not read/export credential files, auth DBs, `*.env`, or `vault/` directories (e.g. Devin's `credentials.toml` is deliberately not read). Don't add repo-local skill install behavior — skill activation is global-only by design. The dump shares this contract: `skipExportFile`/`skipExportDir` in `dump.go` filter auth/credential/env/key material and vault/cache/node_modules dirs out of `export`, so a dump pushed to a sync remote never carries a secret value.

### Transient-failure handling

Because active agents may be writing these files concurrently, reads use `withRetry` (`retry.go`): up to 3 attempts with small backoff, retrying only on transient errors ("database is locked", "busy", "too many open files", etc.) and never on `ErrNotExist`/`ErrPermission`. SQLite opens use `mode=ro` + `busy_timeout`.

## `update` output

`crossmem update <folder>` writes `<folder>/.crossmem/`: `context.md`, `guardrails.md`, `sessions.json`, `sources.json`. This is the durable, committable form of a bundle.

## Site

`site/` is an **Astro** static site (`npm run dev` / `npm run build`; output `site/dist`, gitignored), deployed by `.github/workflows/pages.yml` on pushes to `main` touching `site/**`. Pages live in `src/pages/*.astro` over `src/layouts/Base.astro`, with `src/components/{Term,Card}.astro` and one `src/styles/global.css`. `astro.config.mjs` sets `base: '/crossmemcli'` (project page) and `build.format: 'file'`, so links are written as `base + '/cli'`, never hardcoded.

Two rules the hand-written HTML kept getting wrong: **braces inside a template are Astro expressions** — put brace-bearing samples (JSON, Go literals) in a frontmatter template string and render `{name}`, or escape with `&#123;`; and inside `.steps`, a step's title is an `<h3>`, never a `<strong>` (the CSS makes list headings block-level, which turned inline bold text into stray line breaks). `pre` is pinned to `white-space: pre` so a transcript never reflows.

Design: black background, phosphor-green accent, mono chrome, dark only — no light-mode block, on purpose. Skill-first framing: installing the CLI installs the skill, and `install --skills` is presented as an escape hatch.

## Distribution

Three channels, all built by GoReleaser from one Go binary:

- **Go**: `go install github.com/muthuishere/crossmemcli/cmd/crossmem@latest`
- **npm**: `@muthuishere/crossmem` is a thin JS launcher (`npm/`) that resolves a prebuilt platform package (`@muthuishere/crossmem-<os>-<arch>`), like `windowctl`. Publishing is via GitHub Actions OIDC trusted publishing (`.github/workflows/npm-publish.yml`): **platform packages publish first, the root `@muthuishere/crossmem` last.** When adding npm packages, configure the same trusted publisher for each.
- **Homebrew**: tap cask, pushed to `muthuishere/homebrew-tap` when `HOMEBREW_TAP_GITHUB_TOKEN` is set and generated under `dist/homebrew/` otherwise (`skip_upload` template in `.goreleaser.yaml`, so a local `task snapshot` needs no token).

Cutting a release is one command — `task release -- 0.2.2` — which runs CI, writes the version into every npm package (`scripts/set-version.sh`), commits, tags `v0.2.2` and pushes. The tag drives `.github/workflows/npm-publish.yml`: tests, `goreleaser release --clean` (GitHub release + cask + the binaries the npm packages wrap), then `scripts/npm-publish-oidc.sh`. **Keep that workflow's filename** — npm's trusted-publisher record names the file. See [docs/releasing.md](docs/releasing.md).

<!-- ctx-optimize:begin -->
<ctx-optimize>
  <precondition>Run `command -v ctx-optimize` first. If it is NOT installed, IGNORE this entire
  block and answer by reading the code normally — the store is an optimization, not a requirement
  (install later with `npm install -g @muthuishere/ctx-optimize`, or download the binary). Everything
  below applies ONLY when the command exists.</precondition>
  <store>MULTI-MODULE repo, pre-built knowledge store at `~/ctxoptimize/crossmemcli/` — one graph per module + a navigator, 7 modules declared in `.ctxoptimize/config.json`.</store>
  <use>Use it INSTEAD of grep-and-read chains — PICK BY INTENT: find → `ctx-optimize query "<terms>"` ·
  inspect a symbol → `card <symbol>` · about to EDIT → `change-plan <symbol>` (callers+impact+tests, one
  call) · blast radius → `affected <symbol>` · connection → `path <a> <b>` ·
  list/filter (no jq): `nodes --kind K` / `edges --relation R` / `deps --scope dev`.
  Scope follows your cwd: a module dir answers from that module (zero hits escalate repo-wide); the root
  federates via the navigator (`~/ctxoptimize/crossmemcli/navigator.md`; `--modules all|a,b` widens).
  Output is parsed fact with exact file:line — cite it directly, do NOT re-verify in source.
  Exhaustive literal-string sweeps stay grep's job.</use>
  <deep-doc>The FULL usage card — verify discipline, store-vs-grep ladder, sources (databases/
  buckets/queues/APIs by env-var name), remote push/pull, `up` — is committed at
  `.ctxoptimize/instructions.md`. Read it before deeper store work.</deep-doc>
  <no-local-store>Fresh clone with nothing at `~/ctxoptimize/crossmemcli/`? Run `ctx-optimize up` —
  it pulls the team's prebuilt store when the config declares one, otherwise rebuilds every module store in seconds.</no-local-store>
</ctx-optimize>
<!-- ctx-optimize:end -->
