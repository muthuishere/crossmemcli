# ADR: a per-session text cache for search

- Status: accepted
- Date: 2026-12-29

## Problem

A global search reads every transcript: tens of gigabytes to find text that is about 1% of them.

## Choice

Each session's questions and answers are kept in one file, and a search scans them instead of the transcript (`pkg/crossmem/cache.go`). Matching, ranking and duplicate removal are unchanged, so the hits are the same with and without it.

Issue #2 proposes an index of the turns, updated as sessions change. This is its first half (only questions and answers are kept, only new or changed sessions are read again) without the word and trigram indexes:

- Search matches substrings and counts occurrences, so an index of words with BM25 ranking would change what it returns, and one of trigrams could only narrow the sessions to scan.
- There is little to narrow: scanning all cached text took about 0.25 s on a store of 13,000 sessions. Listing the sessions, which has to happen anyway to see what changed, took about 2 s.
- An index needs segments, merging and its own rules for deletion. A file per session is replaced or removed.

## What makes an entry usable

- The program that wrote it: another build may extract text differently.
- What the listing says about the session, and the size, modification time and (macOS, Linux) inode and change time of every file it is read from. For SQLite stores those files are the database and its write-ahead log, so any write reads all that database's sessions again.
- The longest line and largest turn of the source fit the memory limits of the search.
- The checksum matches.

An entry is written only from a complete read: not after a cancel, a skipped line, a cut turn or an unreadable store, not when a source changed during the read, and not when a source changed in the last two seconds.

## Secrets: not stored, read every time

Search matches the text as it is and hides secrets only in what it prints. Storing redacted text would change the hits, their order and which turns count as duplicates. So a session in which `RedactSecrets` would hide something is not stored: the entry only says to read the source. What the patterns do not recognise is stored, as it is printed by search today.

The cost is that those sessions are read on every search. On the store measured, about one session in nine, and about half of a warm search's time. Storing them in the clear would save that time and put detected secrets in a second place; that was not done.

## Files

- `<user cache folder>/crossmemcli/search/<provider>/<hash>`, beside the gate's lock; folders 0700, files 0600. On Windows the modes mean what the user profile's permissions mean.
- Never exported or synced: it is not a store, and export skips it even if a configured store contains it.
- Written to a temp file and renamed. Not synced to disk: a torn entry fails its checksum and is rebuilt.
- At most `cache.maxMB` (1024). The oldest sessions are dropped first, and are then not cached again while the cache is over half full.
- A search removes entries whose source files changed or are gone, including sessions it was not asked to search. When that would mean checking more than 500 entries (a folder search against a large cache) it is done at most once an hour, because it cost as much as the search itself; a search of everything always removes them. So a deleted session's text can stay until the next search of everything, or the first search an hour after the last check.

## Memory

The cache is used under the gate like any search, so warm searches still take turns. Entries are read one per worker, and hits keep copies, not the entry.

## Not done

A way for warm searches to run side by side without the gate, and a faster check for the sessions that are not stored.
