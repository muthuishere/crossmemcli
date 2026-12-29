# Export / import conversations

`export` writes one `qa.jsonl`. `import` reads it back. For
fine-tuning, `export --format chat` writes `train.jsonl` instead, which `import`
does not read. Neither is a dump of original stores or a raw jsonl of tokens or
model names.

Each `qa.jsonl` line is a full exchange: sessionId, folder, question, answer, time, and
`messages` (user / assistant / tool / thinking). No agent name, no model name,
no tokens.

## Export

```sh
crossmem export .                              # this folder → .crossmem/qa.jsonl
crossmem export --out ~/conversations          # whole machine
crossmem export --provider claude --json
crossmem export --slim --incremental --out ~/qa  # daily sync: what changed since the last run
crossmem export . --format chat                # training pairs → .crossmem/train.jsonl
crossmem export --format chat --out ~/conversations --since 2026-06-01 --until 2026-11-30 --exclude '^Reply with exactly' --min-chars 20
crossmem export . --format chat --replace 'jane doe|jane=>USER' --replace-file rules.txt
```

Pass a folder to keep only sessions whose working directory is that folder.
Omit it to export every session on the machine.

`--out` is the destination **directory**. Default is `<folder>/.crossmem` when a
folder is passed, else `dumpDir` from config / `~/.assets/convdump`.

Filters work with both formats: `--since` / `--until` (inclusive UTC days),
`--exclude <regex>` (repeatable, matches question or answer) and `--min-chars`
(drops a pair whose answer is shorter). Kept and dropped counts go to stderr;
show them to the user.

`--replace 'FROM=>TO'` (repeatable) and `--replace-file` (one rule per line, `#`
comments) rewrite names and home paths in every text field, before the filters.
FROM is a case-insensitive regex, TO may use `$1`, and `\=>` is a literal `=>` in
FROM. The count per rule goes to stderr; a rule with 0 matched nothing. Secrets
are not detected, so tell the user to review the file before sharing it.

Use this when the user wants a training corpus, a RAG corpus, or to carry
conversations to another machine.

## Import

```sh
crossmem import --in ~/conversations           # into dumpDir
crossmem import . --in ~/conversations         # into ./.crossmem/qa.jsonl
crossmem import . --in ~/conversations/qa.jsonl --merge --dry-run
```

`--in` may be the `qa.jsonl` file or a directory that contains one. `--merge`
appends pairs that are not already in the destination. `--dry-run` reports
counts without writing.

Always `--dry-run` first if the destination already has a corpus, and show the
user what it reports.

## The whole trip

```sh
# on the old machine
crossmem export --out ~/conversations

# copy ~/conversations/qa.jsonl however they like

# on the new machine
crossmem import . --in ~/conversations --dry-run
crossmem import . --in ~/conversations
```

## Store dump (`sync` only)

Moving **original** session stores between machines is `sync`, not export/import.
`sync` rclone-copies a store dump. Do not offer `export`/`import` for that.
