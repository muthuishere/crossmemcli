package app

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/muthuishere/crossmemcli/internal/version"
	"github.com/muthuishere/crossmemcli/pkg/crossmem"
	"github.com/muthuishere/crossmemcli/pkg/skillinstall"
	"github.com/muthuishere/crossmemcli/skills"
)

const helpText = `Usage: crossmem [options] [command]

Portable context memory across local agent tools.

Options:
  -V, --version                           output the version number
  -h, --help                              display help for command

Commands:
  init [options]                          scan for agent profiles (claude, codex, karya) and record them in the global config
  scan [options]                          discover local agent session stores on this machine
  search [options] <words>                find questions/answers across every agent (this folder, or --global)
  list [options]                          list available sessions across stores
  sessions [options]                      alias for list
  load [options] [folder]                 print a portable context bundle for a repo or folder
  context [options] [folder]              alias for load
  update [options] [folder]               write .crossmem/context.md and source manifests
  guardrails [folder]                     print active repo instruction file references
  export [options] [folder]               write your sessions as qa.jsonl, or training pairs (no agent/model names)
  import [options] [folder]               import a qa.jsonl into a folder's .crossmem/
  sync [options]                          push (or pull) the dump dir with rclone
  config [options]                        show where each store is looked for, and override it
  cache [clear]                           show or delete the search cache
  install --skills [options]              reinstall the global crossmem-loader skill (installed automatically)
  uninstall --skills [options]            remove the global crossmem-loader skill
  help [command]                          display help for command

Examples:
  crossmem scan
  crossmem list --provider claude --limit 20
  crossmem list --provider devin --limit 10
  crossmem load . --provider codex --limit 5
  crossmem load /path/to/repo --out /tmp/context.md
  crossmem update .
  crossmem export --out ~/conversations
  crossmem export .
  crossmem export --format chat --out ~/conversations
  crossmem import --in ~/conversations
  crossmem import . --in ~/conversations
  crossmem sync --remote hetzbox:companydata/convdump
  crossmem help load
`

const initHelpText = `Usage: crossmem init [options]

Scan this machine for agent profiles and record them in the global config
(~/.config/crossmemcli/config.json, or $CROSSMEM_CONFIG), so list, load and
search cover every account and not just the default one.

Claude Code and Codex can run with several profiles, each a separate session
store: ~/.claude, ~/.claude-work, ~/.claude-personal, ~/.codex-alt, and so on.
init looks in the home directory for those (and Karya's ~/.karya*), skips ones
crossmem already reads, collapses symlinks that point at the same store, and
adds the rest under "extraStores". Run it again whenever you add a profile; it
only ever adds, and changes nothing when nothing is new.

For a store init cannot find (another drive, a mounted home), name it:
  crossmem init --add claude=/Volumes/work/.claude/projects

Options:
  --dry-run                               show what would be added, write nothing
  --add <key>=<path>                      also register this store; key is a provider or provider:kind (repeatable)
  --json                                  print the result as JSON
  -h, --help                              display help for command

Examples:
  crossmem init --dry-run
  crossmem init
  crossmem init --add codex=~/work/.codex/sessions
`

const scanHelpText = `Usage: crossmem scan [options]

Discover known local context stores without reading transcript contents.

Options:
  --json                                  print stores as JSON
  -h, --help                              display help for command

Examples:
  crossmem scan
  crossmem scan --json
`

const searchHelpText = `Usage: crossmem search [options] <words>
       crossmem search [options] --query "<words>" --query "<words>" ...

Find past questions and answers by words, across every agent's sessions
(Claude, Codex, Devin, Copilot, OpenCode, agy,
Grok, Kimi, Gemini). Only questions and answers are
searched, not tool output, so it is fast. Every word must appear in the turn.

Default scope is the current folder (and its git worktrees). Pass --global to
search every folder, or --folder <path> for another one.

Ask for several things in one run with --query: one pass over the transcripts
answers all of them, so do that instead of starting one search per question.
With --json the output is then [{"query": "...", "hits": [...]}].

Only one heavy crossmem command runs at a time, to bound memory (all crossmem
processes together stay within a share of RAM). Others wait their turn and say so.

Each hit shows the date, folder, a short snippet and the session ref to load
with: crossmem load --session <ref>. Identical turns found in more than one
tool are shown once. Keys, tokens and passwords are replaced by [REDACTED].

Options:
  --global                                search every folder, not just this one
  --folder <path>                         search sessions for this folder
  --provider <name>                       agy (antigravity), claude, codex, copilot, copilot-cli, devin, gemini, grok, karya, kimi, opencode, or all (default: all)
  --since <duration>                      only sessions modified within e.g. 30d, 12h (default: all time)
  --limit <number>                        maximum hits, per query (default: 20)
  --query <words>                         one query; repeatable
  --include-current                       also search the session this process is running inside
  --no-worktrees                          match only this folder, not the repo's other git worktrees
  --no-cache                              read every transcript, without the search cache
  --json                                  print hits as JSON
  -h, --help                              display help for command

Examples:
  crossmem search "rate limit"
  crossmem search --global --since 30d npm trusted publishing
  crossmem search --provider codex --json oauth refresh
  crossmem search --global --query "rate limit" --query "oauth refresh"
`

const listHelpText = `Usage: crossmem list [options] [folder]

List available local sessions, most recent first. Pass a folder (positional or
--folder) to show only sessions whose real working directory is that folder,
across all tools — useful for picking which recent session to load.

Each row is numbered with the agent, how long ago it ran (e.g. "15 hours ago"),
the local date/time, and the first/last question so you can confirm which
session to load.

The session this command is running inside is excluded by default — resuming
your own live session just hands you back the context you already have. Pass
--include-current to see it.

Options:
  --provider <name>                       agy (antigravity), claude, codex, copilot, copilot-cli, devin, gemini, grok, karya, kimi, opencode, or all (default: all)
  --folder <path>                         only show sessions whose working directory is this folder
  --limit <number>                        maximum sessions to print (default: 50)
  --include-current                       also show the session this process is running inside
  --subagents                             also list subagent sessions as their own rows (hidden by default)
  --no-worktrees                          match only this folder, not the repo's other git worktrees
  --no-questions                          skip the first/last question lookup (faster)
  --json                                  print sessions as JSON
  -h, --help                              display help for command

Examples:
  crossmem list --limit 5                   # 5 most recent sessions across all tools
  crossmem list . --limit 5                 # 5 most recent sessions for THIS folder
  crossmem list --provider claude --limit 20
  crossmem list /path/to/repo --json
`

const loadHelpText = `Usage: crossmem load [options] [folder]

Print a portable context bundle for a repo or folder. The CLI extracts readable recent
history and references active repo instruction files; the consuming agent decides whether
to summarize or request more context.

Options:
  --provider <name>                       agy (antigravity), claude, codex, copilot, copilot-cli, devin, gemini, grok, karya, kimi, opencode, or all (default: all)
  --limit <number>                        maximum sessions to include (default: 10)
  --mode <summary|full>                   excerpt size (default: defaults.mode from config, else summary)
  --full                                  shorthand for --mode full
  --include-current                       include the session this process is running inside
  --session <ref>                         load one specific session by its handle from list
                                          (a transcript path, or devin:<id>)
  --out <file>                            write bundle to file instead of stdout
  -h, --help                              display help for command

Examples:
  crossmem load .
  crossmem load . --limit 1                 # latest session for this folder (summary)
  crossmem load . --limit 1 --full          # latest session, fuller excerpt
  crossmem load --session /path/to/session.jsonl --full   # one chosen session
  crossmem load --session devin:1a2b3c --full             # a chosen Devin session
  crossmem load /path/to/repo --provider codex --limit 5
  crossmem load . --out .crossmem/context.md

Set a standing preference instead of passing --full every time:
  crossmem config --init, then "defaults": { "mode": "full" }
`

const updateHelpText = `Usage: crossmem update [options] [folder]

Write durable local context files under <folder>/.crossmem.

Files:
  context.md                              portable context bundle
  guardrails.md                           active repo instruction file references
  sessions.json                           selected session metadata
  sources.json                            discovered store and instruction metadata

Options:
  --provider <name>                       agy (antigravity), claude, codex, copilot, copilot-cli, devin, gemini, grok, karya, kimi, opencode, or all (default: all)
  --limit <number>                        maximum sessions to include (default: 10)
  --mode <summary|full>                   excerpt size (default: defaults.mode from config, else summary)
  --full                                  shorthand for --mode full
  --include-current                       include the session this process is running inside
  -h, --help                              display help for command

The output is idempotent: the files carry no generated-at timestamp, and a file
whose content has not changed is left untouched, so re-running writes nothing
and produces no diff.

Examples:
  crossmem update .
  crossmem update /path/to/repo --provider claude --limit 5
`

const exportHelpText = `Usage: crossmem export [options] [folder]

Write one qa.jsonl of every question, the full answer, and everything that
happened in between (tools, results, thinking). No agent name, no model name,
no tokens. Each line is sessionId, folder, q, a, time, messages.

Pass a folder to keep only sessions whose working directory is that folder
(writes <folder>/.crossmem/qa.jsonl). Omit it to export the whole machine.

--format chat writes train.jsonl instead: one training pair per line, as
{"messages":[{"role":"user","content":q},{"role":"assistant","content":a}]}.
Pairs without a question or an answer are skipped. ` + "`import`" + ` reads qa.jsonl only.

The filters below work with both formats. When one is set, or with --format
chat, the number of pairs kept and dropped is printed to stderr.

--replace 'FROM=>TO' rewrites text, in both formats: questions, answers, every
message (tool names and output too) and the folder. FROM is a case-insensitive
regular expression; TO can use its groups as $1, or ${1} before a letter, digit
or underscore. Rules run in the order given, before the filters, and the count
per rule is printed to stderr. Spaces around => are ignored. Write \=> for a
literal => in FROM, and $$ for a literal $ in TO. sessionId and time are never
rewritten.

Options:
  --out <dir>                             output directory (default: <folder>/.crossmem, else dumpDir / ~/.assets/convdump)
  --provider <name>                       agy (antigravity), claude, codex, copilot, copilot-cli, devin, gemini, grok, karya, kimi, opencode, or all (default: all)
  --limit <number>                        max sessions (default: all)
  --format <qa|chat>                      qa writes qa.jsonl, chat writes train.jsonl (default: qa)
  --slim                                  question, answer, folder and time only: no messages, and
                                          tool output and thinking are not read from the stores
  --since <time>                          keep pairs from a YYYY-MM-DD day (UTC), an RFC 3339 time,
                                          or an age (24h, 7d) on
  --incremental                           export only sessions active since the last successful run
                                          (<out>/export-state.json) and merge them into qa.jsonl;
                                          --since then says where to resume from
  --until <YYYY-MM-DD>                    keep pairs up to and including this day (UTC)
  --exclude <regex>                       drop pairs whose question or answer matches; repeatable
  --min-chars <number>                    drop pairs whose answer is shorter
  --replace <FROM=>TO>                    rewrite text that matches FROM; repeatable
  --replace-file <file>                   read rules from a file, one per line; # starts a comment line; repeatable
  --json                                  print the result as JSON
  -h, --help                              display help for command

Examples:
  crossmem export
  crossmem export .
  crossmem export --out ~/conversations
  crossmem export --provider claude --json
  crossmem export --slim --incremental --out ~/qa
  crossmem export --since 24h --out ~/today
  crossmem export --format chat --since 2026-01-01 --exclude '^Reply with exactly' --min-chars 20
  crossmem export --replace 'jane doe|jane=>USER' --replace '/(Users|home)/[^/\s"]+=>/$1/USER'
  crossmem export --format chat --replace-file rules.txt
`

const importHelpText = `Usage: crossmem import [options] [folder]

Import a qa.jsonl written by ` + "`export`" + `. Pass a folder to write
<folder>/.crossmem/qa.jsonl; omit it to use dumpDir / ~/.assets/convdump.

--in may be the qa.jsonl file itself or a directory that contains one.

Options:
  --in <path>                             qa.jsonl file or directory (default: dumpDir / ~/.assets/convdump)
  --out <dir>                             destination directory (default: <folder>/.crossmem, else dumpDir)
  --merge                                 append pairs that are not already in the destination
  --dry-run                               report what would be written without writing
  --json                                  print the result as JSON
  -h, --help                              display help for command

Examples:
  crossmem import --in ~/conversations
  crossmem import . --in ~/conversations
  crossmem import . --in ~/conversations/qa.jsonl --merge --dry-run
`

const syncHelpText = `Usage: crossmem sync [options]

Push a local store dump directory to an rclone remote (or pull it back with
--pull) using the rclone binary on PATH. This mirrors original session stores
between machines. Conversation corpora use ` + "`export`" + ` / ` + "`import`" + ` (qa.jsonl), not sync.

Options:
  --remote <name:path>                    rclone destination/source, e.g. hetzbox:companydata/convdump
                                          (default: sync.remote from the config)
  --out <dir>                             local dump directory (default: dumpDir from config, else ~/.assets/convdump)
  --pull                                  pull from the remote into the local dump dir instead of pushing
  --prune                                 delete files at the destination not present in the source (rclone sync)
  -h, --help                              display help for command

Examples:
  crossmem sync
  crossmem sync --remote hetzbox:companydata/convdump
  crossmem sync --pull --remote hetzbox:companydata/convdump
`

const guardrailsHelpText = `Usage: crossmem guardrails [folder]

Print the repo instruction files an agent should read before acting.

Looks for:
  AGENTS.md
  CLAUDE.md
  .agents/AGENTS.md
  .claude/CLAUDE.md

Examples:
  crossmem guardrails
  crossmem guardrails /path/to/repo
`

const configHelpText = `Usage: crossmem config [options]
       crossmem config set memory.percent <1-20>
       crossmem config set cache.enabled <true|false>
       crossmem config set cache.maxMB <megabytes>

Show the config file location and, for every store, the paths crossmem looks in
on this machine and which of them exist. Use it to check a store was found, or
to see the exact key to override when a tool keeps its sessions somewhere else.

crossmem already knows the macOS, Linux, and Windows locations of each store
(Devin, for example, is ~/.local/share/devin/cli/sessions.db on macOS and Linux
and %APPDATA%\devin\cli\sessions.db on Windows). The config file is for the
cases it cannot know: a portable install, a second drive, a custom data dir.

File: ~/.config/crossmemcli/config.json    (override with $CROSSMEM_CONFIG)

  {
    "defaults": { "mode": "full", "limit": 5 },
    "stores": {
      "devin:sqlite-sessions": "D:/agents/devin/cli/sessions.db",
      "claude": ["~/work/.claude/projects"]
    },
    "extraStores": {
      "opencode": "~/other/opencode/opencode*.db"
    }
  }

  memory        {"percent": N}: share of RAM for all crossmem processes
                together, 1 to 20; unset, 10 up to 16 GB of RAM and 5 above.
                "config set memory.percent N" writes it
  cache         {"enabled": false, "maxMB": N}: the search cache, on by default
                and at most 1024 MB; see "crossmem help cache"
  defaults      what happens with no flags: mode is "summary" or "full",
                limit is a session count. A flag on the command line wins.
  stores        replaces the built-in locations for that store
  extraStores   keeps the built-in locations and adds more
  keys          "provider:kind", or a bare "provider" for its primary store
  values        a path string or a list of them; ~, %VAR%, $VAR and * globs
                are expanded, and a path whose variable is unset is skipped

Options:
  --init                                  write a starter config file if none exists
  --json                                  print resolved stores as JSON
  -h, --help                              display help for command

Examples:
  crossmem config
  crossmem config --init
  crossmem config --json
`

const installHelpText = `Usage: crossmem install --skills [options]

Install the global crossmem-loader skill. This does not create repo-local skill folders.

crossmem does this by itself the first time any command runs after an install or
an upgrade, so this command is only needed to force it or to target one host.
Set CROSSMEM_NO_SKILL_INSTALL=1 to turn the automatic install off; uninstalling
the skill also stops it from coming back.

Options:
  --skills                                required; installs the bundled skill
  --agents                                also target ~/.agents/skills when codex is not on PATH
  -h, --help                              display help for command

Targets:
  ~/.claude/skills/crossmem-loader
  ~/.agents/skills/crossmem-loader        when codex is on PATH or --agents is passed

Examples:
  crossmem install --skills
  crossmem install --skills --agents
`

const uninstallHelpText = `Usage: crossmem uninstall --skills [options]

Remove the global crossmem-loader skill.

Removing the skill also disables the automatic install, so it stays removed.

Options:
  --skills                                required; removes the bundled skill
  --agents                                also target ~/.agents/skills when codex is not on PATH
  -h, --help                              display help for command

Examples:
  crossmem uninstall --skills
  crossmem uninstall --skills --agents
`

func Run(args []string, stdout io.Writer, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		_, _ = fmt.Fprint(stdout, helpText)
		return nil
	}
	if args[0] == "version" || args[0] == "--version" || args[0] == "-V" {
		fmt.Fprintln(stdout, version.String())
		return nil
	}
	if args[0] == "help" {
		return runHelp(args[1:], stdout)
	}
	if args[0] != "install" && args[0] != "uninstall" {
		ensureSkillsInstalled(stderr)
	}
	// A backstop only: what keeps memory bounded is the streaming readers and
	// the one-heavy-command gate. The Go limit is soft.
	debug.SetMemoryLimit(crossmem.HeapLimit())
	// The live heap is small and the garbage large, so the default collects
	// thousands of times a run. Collect less often, within the limit above.
	debug.SetGCPercent(300)

	switch args[0] {
	case "init":
		return runInit(args[1:], stdout)
	case "scan":
		return runScan(args[1:], stdout)
	case "search":
		return runSearch(args[1:], stdout)
	case "list", "sessions":
		return runList(args[1:], stdout)
	case "load", "context":
		return runLoad(args[1:], stdout)
	case "guardrails":
		return runGuardrails(args[1:], stdout)
	case "update":
		return runUpdate(args[1:], stdout)
	case "export":
		return runExport(args[1:], stdout, stderr)
	case "import":
		return runImport(args[1:], stdout)
	case "sync":
		return runSync(args[1:], stdout)
	case "config":
		return runConfig(args[1:], stdout)
	case "cache":
		return runCache(args[1:], stdout)
	case "install":
		return runTopLevelSkillAction("install", args[1:], stdout, stderr)
	case "uninstall":
		return runTopLevelSkillAction("uninstall", args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown command %q\n\n%s", args[0], helpText)
	}
}

func runHelp(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stdout, helpText)
		return nil
	}
	text, ok := commandHelp(args[0])
	if !ok {
		return fmt.Errorf("unknown command %q\n\n%s", args[0], helpText)
	}
	_, _ = fmt.Fprint(stdout, text)
	return nil
}

func commandHelp(command string) (string, bool) {
	switch command {
	case "init":
		return initHelpText, true
	case "scan":
		return scanHelpText, true
	case "search":
		return searchHelpText, true
	case "list", "sessions":
		return listHelpText, true
	case "load", "context":
		return loadHelpText, true
	case "update":
		return updateHelpText, true
	case "export":
		return exportHelpText, true
	case "import":
		return importHelpText, true
	case "sync":
		return syncHelpText, true
	case "guardrails":
		return guardrailsHelpText, true
	case "config":
		return configHelpText, true
	case "cache":
		return cacheHelpText, true
	case "install":
		return installHelpText, true
	case "uninstall":
		return uninstallHelpText, true
	default:
		return "", false
	}
}

func isHelpRequest(args []string) bool {
	for _, arg := range args {
		if arg == "--help" || arg == "-h" {
			return true
		}
	}
	return false
}

func runGuardrails(args []string, stdout io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, guardrailsHelpText)
		return nil
	}
	folder := "."
	if len(args) > 0 {
		folder = args[0]
	}
	text, err := crossmem.BuildGuardrails(folder)
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(stdout, text)
	return err
}

func runUpdate(args []string, stdout io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, updateHelpText)
		return nil
	}
	args, cwd := extractPositionalFolder(args)
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", "all", "provider")
	limit := fs.Int("limit", 10, "limit")
	full := fs.Bool("full", false, "write fuller per-session excerpts")
	mode := fs.String("mode", crossmem.ModeSummary, "summary or full")
	includeCurrent := fs.Bool("include-current", false, "include the session this process is running inside")
	noWorktrees := fs.Bool("no-worktrees", false, "match only this folder, not the repository's other git worktrees")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if cwd == "" {
		cwd = "."
	}
	result, err := crossmem.UpdateContext(crossmem.ListOptions{
		Provider:            *provider,
		CWD:                 cwd,
		Limit:               resolveLimit(fs, limit, 10),
		Full:                resolveMode(fs, mode, full),
		IncludeCurrent:      *includeCurrent,
		SkipLinkedWorktrees: *noWorktrees,
	})
	if err != nil {
		return err
	}
	for _, path := range result.Written {
		fmt.Fprintf(stdout, "Wrote %s\n", path)
	}
	for _, path := range result.Unchanged {
		fmt.Fprintf(stdout, "Unchanged %s\n", path)
	}
	return nil
}

// repeatedFlag collects every value of a flag that may be passed more than once.
type repeatedFlag []string

func (r *repeatedFlag) String() string { return strings.Join(*r, ", ") }

func (r *repeatedFlag) Set(value string) error {
	*r = append(*r, value)
	return nil
}

// waitersReserve is what twenty commands waiting for the gate hold between
// them, about 17 MB each.
const waitersReserve = 340 << 20

// leaveRoomForWaiters collects harder during a full export on a small budget.
// It carries whole turns with their tool output, and with the usual settings
// could leave too little for the commands queued behind it. It costs a little
// time and drops no more text.
func leaveRoomForWaiters(total int64) {
	if total >= 2<<30 {
		return
	}
	debug.SetMemoryLimit(max((total-waitersReserve)/2, 64<<20))
	debug.SetGCPercent(100)
}

func runExport(args []string, stdout io.Writer, stderr io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, exportHelpText)
		return nil
	}
	args, positional := extractPositionalFolder(args)
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	out := fs.String("out", "", "output directory")
	provider := fs.String("provider", "all", "provider")
	jsonOut := fs.Bool("json", false, "print the result as JSON")
	limit := fs.Int("limit", 0, "max sessions")
	format := fs.String("format", crossmem.ExportFormatQA, "qa or chat")
	since := fs.String("since", "", "keep pairs from this day, time or age on")
	slim := fs.Bool("slim", false, "no messages")
	incremental := fs.Bool("incremental", false, "merge what changed since the last run")
	until := fs.String("until", "", "last day to keep, YYYY-MM-DD")
	minChars := fs.Int("min-chars", 0, "shortest answer to keep")
	var exclude repeatedFlag
	fs.Var(&exclude, "exclude", "regular expression to drop; repeatable")
	// Both flags append to one list, so rules run in command-line order.
	var replace repeatedFlag
	fs.Var(&replace, "replace", "FROM=>TO rule; repeatable")
	fs.Func("replace-file", "file of FROM=>TO rules; repeatable", func(path string) error {
		rules, err := crossmem.ReadReplaceFile(path)
		replace = append(replace, rules...)
		return err
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if positional == "" && fs.NArg() > 0 {
		positional = fs.Arg(0)
	}
	if !*slim {
		leaveRoomForWaiters(crossmem.MemoryLimits().Total)
	}
	sp := startSpinner(os.Stderr, "Exporting conversations…")
	conv, err := crossmem.ExportConversations(crossmem.ConvExportOptions{
		Slim:        *slim,
		Incremental: *incremental,
		Out:         *out,
		Provider:    *provider,
		CWD:         positional,
		Limit:       *limit,
		Format:      *format,
		Since:       *since,
		Until:       *until,
		Exclude:     exclude,
		MinChars:    *minChars,
		Replace:     replace,
	})
	sp.Stop()
	if err != nil {
		return err
	}
	if d := conv.Dropped; d != nil {
		fmt.Fprintf(stderr, "Kept %d pairs. Dropped: %d empty, %d --since, %d --until, %d --exclude, %d --min-chars\n",
			conv.QAPairs, d.Empty, d.Since, d.Until, d.Exclude, d.MinChars)
	}
	for _, r := range conv.Replaced {
		fmt.Fprintf(stderr, "Replaced %d: %s\n", r.Count, r.Rule)
	}
	if *jsonOut {
		return writeJSON(stdout, conv)
	}
	if conv.Added != nil {
		fmt.Fprintf(stdout, "Exported %d sessions, %d Q&A pairs, %d new, to %s\n", conv.Sessions, conv.QAPairs, *conv.Added, conv.QAFile)
		return nil
	}
	fmt.Fprintf(stdout, "Exported %d sessions, %d Q&A pairs to %s\n", conv.Sessions, conv.QAPairs, conv.QAFile)
	return nil
}

func runImport(args []string, stdout io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, importHelpText)
		return nil
	}
	args, positional := extractPositionalFolder(args)
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	in := fs.String("in", "", "qa.jsonl file or directory")
	out := fs.String("out", "", "destination directory")
	merge := fs.Bool("merge", false, "append pairs not already in the destination")
	dryRun := fs.Bool("dry-run", false, "report what would be written without writing")
	jsonOut := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if positional == "" && fs.NArg() > 0 {
		positional = fs.Arg(0)
	}
	res, err := crossmem.ImportConversations(crossmem.ConvImportOptions{
		In:     *in,
		Out:    *out,
		CWD:    positional,
		DryRun: *dryRun,
		Merge:  *merge,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSON(stdout, res)
	}
	verb := "Imported"
	if *dryRun {
		verb = "Would import"
	}
	fmt.Fprintf(stdout, "%s %d Q&A pairs to %s\n", verb, res.Added, res.QAFile)
	if *merge {
		fmt.Fprintf(stdout, "  source: %d pairs in %s\n", res.QAPairs, res.Source)
	}
	return nil
}

func runSync(args []string, stdout io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, syncHelpText)
		return nil
	}
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	remote := fs.String("remote", "", "rclone remote path")
	out := fs.String("out", "", "local dump directory")
	pull := fs.Bool("pull", false, "pull from the remote into the local dump dir")
	prune := fs.Bool("prune", false, "delete destination files not present in the source")
	if err := fs.Parse(args); err != nil {
		return err
	}
	sp := startSpinner(os.Stderr, "Syncing with rclone…")
	res, err := crossmem.SyncDump(crossmem.SyncOptions{Remote: *remote, Pull: *pull, Prune: *prune, Out: *out})
	sp.Stop()
	if err != nil {
		return err
	}
	direction := "->"
	if res.Pull {
		direction = "<-"
	}
	fmt.Fprintf(stdout, "Synced %s %s %s\n", res.DumpDir, direction, res.Remote)
	if res.Output != "" {
		fmt.Fprintln(stdout, res.Output)
	}
	return nil
}

func humanBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

const cacheHelpText = `Usage: crossmem cache [--json]
       crossmem cache clear

Show or delete the search cache: each session's questions and answers, kept so a
later search reads only what changed. It never changes what a search returns.

It holds conversation text, in files only you can read (0600, in a 0700 folder
under your user cache folder), and is never exported or synced. Sessions in
which search would hide a key, token or password are not stored; they are read
again every time.

Turn it off for one search with --no-cache, or always with
"crossmem config set cache.enabled false". Bound it with
"crossmem config set cache.maxMB N" (default 1024); the oldest sessions go first.

Options:
  --json                                  print as JSON
  -h, --help                              display help for command
`

func runCache(args []string, stdout io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, cacheHelpText)
		return nil
	}
	if len(args) == 1 && args[0] == "clear" {
		if err := crossmem.ClearSearchCache(); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "search cache cleared")
		return nil
	}
	if len(args) > 1 || len(args) == 1 && args[0] != "--json" {
		return fmt.Errorf("usage: crossmem cache [--json | clear]")
	}
	info := crossmem.SearchCacheInfo()
	if len(args) == 1 {
		return writeJSON(stdout, info)
	}
	if info.Note != "" {
		fmt.Fprintf(stdout, "note:    %s\n", info.Note)
	}
	fmt.Fprintf(stdout, "folder:  %s\nenabled: %t\nsize:    %d sessions, %.1f MB of at most %d MB\n",
		info.Dir, info.Enabled, info.Entries, float64(info.Bytes)/(1<<20), info.MaxBytes>>20)
	return nil
}

func runConfig(args []string, stdout io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, configHelpText)
		return nil
	}
	if len(args) > 0 && args[0] == "set" {
		if len(args) == 3 && strings.HasPrefix(args[1], "cache.") {
			path, cache, err := crossmem.SetCache(strings.TrimPrefix(args[1], "cache."), args[2])
			if err != nil {
				return err
			}
			if cache.Note != "" {
				fmt.Fprintf(stdout, "note: %s\n", cache.Note)
			}
			value := strconv.Itoa(cache.MaxMB)
			if cache.Enabled != nil {
				value = strconv.FormatBool(*cache.Enabled)
			}
			fmt.Fprintf(stdout, "%s = %s in %s\n", args[1], value, path)
			return nil
		}
		if len(args) != 3 || args[1] != "memory.percent" {
			return fmt.Errorf("usage: crossmem config set memory.percent|cache.enabled|cache.maxMB <value>")
		}
		path, memory, err := crossmem.SetMemoryPercent(args[2])
		if err != nil {
			return err
		}
		if memory.Note != "" {
			fmt.Fprintf(stdout, "note: %s\n", memory.Note)
		}
		fmt.Fprintf(stdout, "memory.percent = %g in %s\n", memory.Percent, path)
		return nil
	}
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	initFlag := fs.Bool("init", false, "write a starter config file")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *initFlag {
		path, created, err := crossmem.InitConfig()
		if err != nil {
			return err
		}
		if created {
			fmt.Fprintf(stdout, "Wrote %s\n", path)
		} else {
			fmt.Fprintf(stdout, "Config already exists at %s\n", path)
		}
		return nil
	}

	// A malformed config is reported here rather than swallowed, because this is
	// the command someone runs when their override is not taking effect.
	config, loadErr := crossmem.LoadConfig()
	stores := crossmem.EffectiveStores()
	if *jsonOut {
		payload := struct {
			Config crossmem.Config           `json:"config"`
			Memory crossmem.MemoryLimit      `json:"memory"`
			Error  string                    `json:"error,omitempty"`
			Stores []crossmem.StoreCandidate `json:"stores"`
		}{Config: config, Stores: stores, Memory: crossmem.MemoryLimits()}
		if loadErr != nil {
			payload.Error = loadErr.Error()
		}
		return writeJSON(stdout, payload)
	}

	fmt.Fprintf(stdout, "config: %s\n", config.Path)
	fmt.Fprintf(stdout, "exists: %t\n", config.Exists)
	if loadErr != nil {
		fmt.Fprintf(stdout, "error:  %v\n", loadErr)
		fmt.Fprintf(stdout, "        the file is ignored in full; built-in defaults and locations are in use\n")
	}
	// Report what is actually in effect, not what the file asked for: a config
	// that failed to load is discarded, and printing its values would describe
	// behaviour the user is not getting.
	defaults := crossmem.UserDefaults()
	mode := defaults.Mode
	if mode == "" {
		mode = crossmem.ModeSummary + " (built-in)"
	}
	memory := crossmem.MemoryLimits()
	if memory.Note != "" {
		fmt.Fprintf(stdout, "note:   %s\n", memory.Note)
	}
	source := "default for this machine"
	if memory.Set {
		source = "set in the config"
	}
	fmt.Fprintf(stdout, "memory:        %g%% of RAM (%s), %d MB for all crossmem processes together\n", memory.Percent, source, memory.Total>>20)
	fmt.Fprintf(stdout, "default mode:  %s\n", mode)
	if defaults.Limit > 0 {
		fmt.Fprintf(stdout, "default limit: %d\n", defaults.Limit)
	}
	fmt.Fprintln(stdout)
	for _, store := range stores {
		found := "not found"
		if len(store.Resolved) > 0 {
			found = strings.Join(store.Resolved, ", ")
		}
		fmt.Fprintf(stdout, "%s\n", store.Key)
		fmt.Fprintf(stdout, "  found: %s\n", found)
		for _, candidate := range store.Sources {
			fmt.Fprintf(stdout, "  looks in: %s\n", candidate)
		}
	}
	return nil
}

func runScan(args []string, stdout io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, scanHelpText)
		return nil
	}
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	stores, err := crossmem.DiscoverStores()
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSON(stdout, stores)
	}
	defer func() {
		var fresh []string
		for _, p := range crossmem.DiscoverProfiles() {
			if !p.Registered {
				fresh = append(fresh, p.Path)
			}
		}
		if len(fresh) > 0 {
			fmt.Fprintf(stdout, "\n%d agent profile(s) found that crossmem does not read yet: %s\nrun `crossmem init` to add them\n", len(fresh), strings.Join(fresh, ", "))
		}
	}()
	for _, store := range stores {
		fmt.Fprintf(stdout, "%s: %s\n", store.Provider, store.Path)
		fmt.Fprintf(stdout, "  kind: %s\n", store.Kind)
		fmt.Fprintf(stdout, "  exists: %t\n", store.Exists)
		if store.Files != nil {
			fmt.Fprintf(stdout, "  files: %d\n", *store.Files)
		}
		if store.Bytes != nil {
			fmt.Fprintf(stdout, "  bytes: %d\n", *store.Bytes)
		}
		if store.Note != "" {
			fmt.Fprintf(stdout, "  note: %s\n", store.Note)
		}
	}
	return nil
}

func runList(args []string, stdout io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, listHelpText)
		return nil
	}
	args, positional := extractPositionalFolder(args)
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", "all", "provider")
	folder := fs.String("folder", "", "folder")
	limit := fs.Int("limit", 50, "limit")
	jsonOut := fs.Bool("json", false, "print JSON")
	includeCurrent := fs.Bool("include-current", false, "include the session this process is running inside")
	subagents := fs.Bool("subagents", false, "also list subagent sessions as their own rows")
	noQuestions := fs.Bool("no-questions", false, "skip the first/last question lookup")
	noWorktrees := fs.Bool("no-worktrees", false, "match only this folder, not the repository's other git worktrees")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// A folder (positional or --folder) scopes the listing to sessions whose
	// real working directory is that folder, across all tools.
	cwd := positional
	if cwd == "" {
		cwd = *folder
	}
	sp := startSpinner(os.Stderr, "Scanning sessions…")
	sessions, err := crossmem.ListSessions(crossmem.ListOptions{
		Provider:            *provider,
		CWD:                 cwd,
		Limit:               resolveLimit(fs, limit, 50),
		IncludeCurrent:      *includeCurrent,
		Questions:           !*noQuestions,
		IncludeSubagents:    *subagents,
		SkipLinkedWorktrees: *noWorktrees,
	})
	sp.Stop()
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSON(stdout, sessions)
	}
	for i, session := range sessions {
		marker := ""
		if session.Current {
			marker = "  [current session]"
		}
		ago := session.Ago
		if ago == "" {
			ago = session.Modified.Format("2006-01-02 15:04")
		}
		fmt.Fprintf(stdout, "%d. %s  (%s)  %s%s\n", i+1, session.Provider, ago, session.Modified.Local().Format("2006-01-02 15:04"), marker)
		if session.LastQuestion != "" {
			fmt.Fprintf(stdout, "  last:      %s\n", oneLine(session.LastQuestion, 140))
		}
		if session.FirstQuestion != "" && session.FirstQuestion != session.LastQuestion {
			fmt.Fprintf(stdout, "  first:     %s\n", oneLine(session.FirstQuestion, 140))
		}
		if session.Title != "" && session.Title != session.FirstQuestion && session.Title != session.LastQuestion {
			fmt.Fprintf(stdout, "  title:     %s\n", oneLine(session.Title, 140))
		}
		if session.Workspace != "" {
			fmt.Fprintf(stdout, "  workspace: %s\n", session.Workspace)
		}
		fmt.Fprintf(stdout, "  ref:       %s\n", session.Ref)
	}
	return nil
}

// oneLine collapses a value to a single truncated line. Titles and questions
// are arbitrary user prose — a Devin title can be an entire multi-line prompt —
// and a listing is only scannable if every row is one line.
func oneLine(value string, max int) string {
	value = strings.Join(strings.Fields(value), " ")
	if len(value) <= max {
		return value
	}
	return strings.TrimSpace(value[:max]) + "…"
}

func runLoad(args []string, stdout io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, loadHelpText)
		return nil
	}
	args, cwd := extractPositionalFolder(args)
	fs := flag.NewFlagSet("load", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", "all", "provider")
	limit := fs.Int("limit", 10, "limit")
	out := fs.String("out", "", "output file")
	full := fs.Bool("full", false, "emit fuller per-session excerpts instead of the compact summary")
	mode := fs.String("mode", crossmem.ModeSummary, "summary or full")
	includeCurrent := fs.Bool("include-current", false, "include the session this process is running inside")
	session := fs.String("session", "", "load one specific session transcript by path")
	noWorktrees := fs.Bool("no-worktrees", false, "match only this folder, not the repository's other git worktrees")
	if err := fs.Parse(args); err != nil {
		return err
	}
	wantFull := resolveMode(fs, mode, full)
	wantLimit := resolveLimit(fs, limit, 10)
	folder := ""
	if fs.NArg() > 0 {
		folder = fs.Arg(0)
	}
	if cwd == "" {
		cwd = folder
	}
	sp := startSpinner(os.Stderr, "Loading context…")
	var bundle string
	var err error
	if *session != "" {
		bundle, err = crossmem.BuildSessionContext(*session, cwd, wantFull)
	} else {
		bundle, err = crossmem.BuildContext(crossmem.ListOptions{
			Provider:            *provider,
			CWD:                 cwd,
			Limit:               wantLimit,
			Full:                wantFull,
			IncludeCurrent:      *includeCurrent,
			SkipLinkedWorktrees: *noWorktrees,
		})
	}
	sp.Stop()
	if err != nil {
		return err
	}
	if *out != "" {
		path := expandHome(*out)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(bundle), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Wrote %s\n", path)
		return nil
	}
	_, err = fmt.Fprint(stdout, bundle)
	return err
}

// resolveMode decides summary vs full. Precedence: an explicit flag on this
// command line, then the user config's defaults.mode, then summary. `--full`
// stays supported as the older spelling of `--mode full`.
func resolveMode(fs *flag.FlagSet, mode *string, full *bool) bool {
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	switch {
	case explicit["mode"]:
		return *mode == crossmem.ModeFull
	case explicit["full"]:
		return *full
	default:
		return crossmem.UserDefaults().Full()
	}
}

// resolveLimit prefers an explicit --limit, then defaults.limit, then the
// command's own default.
func resolveLimit(fs *flag.FlagSet, limit *int, builtin int) int {
	explicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "limit" {
			explicit = true
		}
	})
	if explicit {
		return *limit
	}
	if configured := crossmem.UserDefaults().Limit; configured > 0 {
		return configured
	}
	return builtin
}

func extractPositionalFolder(args []string) ([]string, string) {
	filtered := make([]string, 0, len(args))
	folder := ""
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			filtered = append(filtered, arg)
			if flagTakesValue(arg) && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				filtered = append(filtered, args[i+1])
				i++
			}
			continue
		}
		if folder == "" {
			folder = arg
			continue
		}
		filtered = append(filtered, arg)
	}
	return filtered, folder
}

func flagTakesValue(arg string) bool {
	name := strings.TrimLeft(arg, "-")
	if name == "" || strings.Contains(name, "=") {
		return false
	}
	switch name {
	case "json", "full", "include-current", "subagents", "no-worktrees", "no-cache", "no-questions", "merge",
		"global", "dry-run", "force", "prune", "pull", "skills", "agents", "help", "h",
		"version", "V", "init":
		return false
	default:
		return true
	}
}

func runTopLevelSkillAction(verb string, args []string, stdout io.Writer, stderr io.Writer) error {
	if isHelpRequest(args) {
		if verb == "uninstall" {
			_, _ = fmt.Fprint(stdout, uninstallHelpText)
		} else {
			_, _ = fmt.Fprint(stdout, installHelpText)
		}
		return nil
	}
	fs := flag.NewFlagSet(verb, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	skillsFlag := fs.Bool("skills", false, "install or remove the bundled crossmem-loader skill")
	agents := fs.Bool("agents", false, "also target ~/.agents/skills even when codex is not on PATH")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("crossmem %s: %w", verb, err)
	}
	if !*skillsFlag {
		return fmt.Errorf("crossmem %s: --skills is required", verb)
	}
	if len(fs.Args()) != 0 {
		return fmt.Errorf("crossmem %s: unexpected arguments: %s", verb, strings.Join(fs.Args(), " "))
	}
	return executeSkillAction(verb, *agents, stdout, stderr)
}

func executeSkillAction(label string, agents bool, stdout io.Writer, stderr io.Writer) error {
	includeAgents := resolveIncludeAgents(agents)
	targets, err := skillinstall.DefaultTargets(includeAgents)
	if err != nil {
		return err
	}
	var results []skillinstall.Result
	if strings.HasSuffix(label, "uninstall") {
		results, err = skillinstall.Uninstall(skills.Loader, targets)
	} else {
		results, err = skillinstall.Install(skills.FS, skills.Loader, targets)
	}
	if err != nil {
		return err
	}
	if strings.HasSuffix(label, "uninstall") {
		// Keep the next command from silently putting it back.
		writeSkillStamp(skillStampDisabled)
	} else if fingerprint, ferr := bundledSkillFingerprint(); ferr == nil {
		writeSkillStamp(fingerprint)
	}
	for _, result := range results {
		fmt.Fprintf(stdout, "%s: %s at %s\n", result.Host, result.Action, result.Path)
	}
	if !includeAgents {
		fmt.Fprintln(stderr, "crossmem: skipped agents skill target because codex was not found on PATH; pass --agents to force it")
	}
	return nil
}

func resolveIncludeAgents(force bool) bool {
	if force {
		return true
	}
	_, err := exec.LookPath("codex")
	return err == nil
}

func runSearch(args []string, stdout io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, searchHelpText)
		return nil
	}
	// Words may sit anywhere among the flags, so split them out first.
	flagArgs := []string{}
	words := []string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			flagArgs = append(flagArgs, arg)
			if flagTakesValue(arg) && i+1 < len(args) {
				flagArgs = append(flagArgs, args[i+1])
				i++
			}
			continue
		}
		words = append(words, arg)
	}
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	global := fs.Bool("global", false, "search every folder")
	folder := fs.String("folder", "", "folder")
	provider := fs.String("provider", "all", "provider")
	since := fs.String("since", "", "only sessions modified within this duration")
	limit := fs.Int("limit", 20, "limit")
	jsonOut := fs.Bool("json", false, "print JSON")
	includeCurrent := fs.Bool("include-current", false, "include the current session")
	noWorktrees := fs.Bool("no-worktrees", false, "match only this folder")
	noCache := fs.Bool("no-cache", false, "read every transcript")
	var queries repeatedFlag
	fs.Var(&queries, "query", "one query; repeatable")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	multi := len(queries) > 0
	if query := strings.TrimSpace(strings.Join(words, " ")); query != "" {
		queries = append(repeatedFlag{query}, queries...)
	}
	if len(queries) == 0 {
		return fmt.Errorf("crossmem search: give the words to look for\n\n%s", searchHelpText)
	}
	cwd := *folder
	if !*global && cwd == "" {
		cwd, _ = os.Getwd()
	}
	var window time.Duration
	if *since != "" {
		d, err := parseSince(*since)
		if err != nil {
			return err
		}
		window = d
	}
	sp := startSpinner(os.Stderr, "Searching sessions…")
	results, err := crossmem.SearchSessionsMany(crossmem.SearchOptions{
		Provider:            *provider,
		CWD:                 cwd,
		Since:               window,
		Limit:               *limit,
		IncludeCurrent:      *includeCurrent,
		SkipLinkedWorktrees: *noWorktrees,
		NoCache:             *noCache,
	}, queries)
	sp.Stop()
	if err != nil {
		return err
	}
	for i := range results {
		if results[i].Hits == nil {
			results[i].Hits = []crossmem.Hit{}
		}
	}
	if *jsonOut {
		// One positional query keeps the plain array of hits.
		if !multi {
			return writeJSON(stdout, results[0].Hits)
		}
		return writeJSON(stdout, results)
	}
	for _, result := range results {
		if multi {
			fmt.Fprintf(stdout, "== %s\n", result.Query)
		}
		printHits(stdout, result.Hits)
	}
	return nil
}

func printHits(stdout io.Writer, hits []crossmem.Hit) {
	if len(hits) == 0 {
		fmt.Fprintln(stdout, "no matches")
		return
	}
	for i, h := range hits {
		when := h.Time
		if t, err := time.Parse(time.RFC3339, h.Time); err == nil {
			when = t.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(stdout, "%d. %s  %s  (%s)\n", i+1, h.Provider, when, h.In)
		if h.Folder != "" {
			fmt.Fprintf(stdout, "  folder:  %s\n", h.Folder)
		}
		fmt.Fprintf(stdout, "  match:   %s\n", h.Snippet)
		if h.In == "answer" && h.Question != "" {
			fmt.Fprintf(stdout, "  asked:   %s\n", h.Question)
		}
		fmt.Fprintf(stdout, "  load:    crossmem load --session %s\n", h.Ref)
	}
}

// parseSince accepts Go durations plus a d (days) and w (weeks) suffix.
func parseSince(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	for suffix, unit := range map[string]time.Duration{"d": 24 * time.Hour, "w": 7 * 24 * time.Hour} {
		if strings.HasSuffix(value, suffix) {
			n, err := strconv.Atoi(strings.TrimSuffix(value, suffix))
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("crossmem search: bad --since %q (try 30d, 12h)", value)
			}
			return time.Duration(n) * unit, nil
		}
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("crossmem search: bad --since %q (try 30d, 12h)", value)
	}
	return d, nil
}

type addFlag map[string][]string

func (a addFlag) String() string { return "" }
func (a addFlag) Set(value string) error {
	key, path, ok := strings.Cut(value, "=")
	if !ok || strings.TrimSpace(key) == "" || strings.TrimSpace(path) == "" {
		return fmt.Errorf("want <key>=<path>, got %q", value)
	}
	a[strings.TrimSpace(key)] = append(a[strings.TrimSpace(key)], strings.TrimSpace(path))
	return nil
}

func runInit(args []string, stdout io.Writer) error {
	if isHelpRequest(args) {
		_, _ = fmt.Fprint(stdout, initHelpText)
		return nil
	}
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dry := fs.Bool("dry-run", false, "show what would be added")
	jsonOut := fs.Bool("json", false, "print JSON")
	add := addFlag{}
	fs.Var(add, "add", "register a store as key=path")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("crossmem init: %w", err)
	}
	res, err := crossmem.InitProfiles(crossmem.InitOptions{DryRun: *dry, Add: add})
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSON(stdout, res)
	}
	for _, p := range res.Already {
		fmt.Fprintf(stdout, "have   %-22s %s\n", p.Key, p.Path)
	}
	verb := "added "
	if *dry {
		verb = "would add"
	}
	for _, p := range res.Added {
		fmt.Fprintf(stdout, "%s %-22s %s\n", verb, p.Key, p.Path)
	}
	switch {
	case len(res.Added) == 0:
		fmt.Fprintf(stdout, "nothing new to add (config: %s)\n", res.Config)
	case *dry:
		fmt.Fprintf(stdout, "dry run: nothing written (config: %s)\n", res.Config)
	default:
		fmt.Fprintf(stdout, "wrote %s\n", res.Config)
	}
	return nil
}
