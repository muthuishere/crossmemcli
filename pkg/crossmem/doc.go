// Package crossmem reads the local session stores of agent tools — Claude
// Code, Codex, Devin, Copilot (VS Code and CLI), Antigravity (agy), OpenCode, Grok, Kimi Code
// and the Gemini CLI — so one agent can see what another did in a folder.
//
// Construct a Client and ask it for sessions:
//
//	c, err := crossmem.New(crossmem.Options{})
//	sessions, err := c.List(ctx, crossmem.ListOptions{CWD: root, Limit: 5})
//	tr, err := c.Transcript(ctx, sessions[0].Ref) // typed events
//	md, err := c.Load(ctx, sessions[0].Ref, crossmem.LoadFull)
//	rules, err := c.Guardrails(root)
//
// Client.Export, Client.Import and Client.ExportPairs do what `crossmem export`
// and `crossmem import` do.
//
// A Client holds its own config, current-session ids, and debug writer, so
// several can run in one process. Every read is read-only; credential files,
// auth databases, and env files are never opened.
//
// # Memory
//
// Every call that reads sessions takes a per-user gate, shared with other
// processes and the crossmem command, so one runs at a time and all of them
// stay within one share of physical RAM. A waiting call returns when its
// context is done. Set the share with Options.MemoryPercent (the user's config
// limit still applies; the lower wins) and read it with Client.MemoryLimit. The
// package never calls debug.SetMemoryLimit; a host may pass it
// Client.HeapLimit.
//
// crossmem does not summarise or judge what it returns. Repo instruction files
// (Guardrails) are authoritative; session transcripts are context only.
//
// # Compatibility
//
// The package follows semantic versioning from v0.2.0. The JSON field names of
// Session, Store, QARecord, Transcript, and Event are frozen: fields may be
// added, never renamed or removed.
package crossmem
