package crossmem

import (
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// sessionSource is a provider whose sessions are read through one uniform
// shape: list them, load one by id, and turn one into conversational events.
// Grok, Kimi Code, the Gemini CLI and the Antigravity CLI each keep a store
// that is neither one JSONL file per session nor the SQLite layouts of Devin
// and OpenCode, so instead of threading four more cases through every switch,
// each declares a source here and the preview, question and export paths are
// derived from its events.
//
// Every source hands out refs of the form "<provider>:<id>", so a ref from List
// always routes back to the provider that produced it.
type sessionSource struct {
	provider string
	list     func(c *Client, limit int, folders []string, includeSubagents bool) ([]Session, error)
	load     func(c *Client, id string) (Session, error)
	// events returns the session's turns in order. textOnly asks for user and
	// assistant text only, so a slim export never decodes tool traffic.
	events func(c *Client, session Session, textOnly bool) []event
}

var sessionSources = []sessionSource{grokSource, kimiSource, geminiSource, antigravitySource}

func sourceFor(provider string) (sessionSource, bool) {
	for _, src := range sessionSources {
		if src.provider == provider {
			return src, true
		}
	}
	return sessionSource{}, false
}

// sourceForRef routes a "<provider>:<id>" ref to its source.
func sourceForRef(ref string) (sessionSource, string, bool) {
	for _, src := range sessionSources {
		if id, ok := strings.CutPrefix(ref, src.provider+":"); ok {
			return src, id, true
		}
	}
	return sessionSource{}, "", false
}

// sourcePreview renders a source session the way the other providers render
// theirs: one "role: text" chunk per user or assistant turn, fitted to budget.
func (c *Client) sourcePreview(src sessionSource, session Session, maxChars int) string {
	var chunks []string
	for _, ev := range src.events(c, session, true) {
		if ev.kind != "user" && ev.kind != "assistant" {
			continue
		}
		if text := roleText(ev.kind, ev.text); text != "" {
			chunks = append(chunks, text)
		}
	}
	return fitPreview(chunks, "\n", maxChars)
}

// sourceQuestions is the first and last thing the user asked.
func (c *Client) sourceQuestions(src sessionSource, session Session) (string, string) {
	first, last := "", ""
	for _, ev := range src.events(c, session, true) {
		if ev.kind != "user" || ev.text == "" {
			continue
		}
		if first == "" {
			first = ev.text
		}
		last = ev.text
	}
	return first, last
}

// listDirSessions reads one metadata file per session directory concurrently
// and keeps the newest sessions that match the folder filter. read returns ok
// false for a directory that is not a session (or has nothing to export).
func (c *Client) listDirSessions(dirs []string, limit int, folders []string, read func(dir string) (Session, bool)) ([]Session, error) {
	sessions := make([]Session, len(dirs))
	keep := make([]bool, len(dirs))
	sem := make(chan struct{}, previewWorkers)
	var wg sync.WaitGroup
	for i := range dirs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if c.canceled() != nil {
				return
			}
			s, ok := read(dirs[i])
			if !ok {
				return
			}
			if len(folders) > 0 && !matchesAnyFolder(s.Workspace, folders) {
				return
			}
			sessions[i], keep[i] = s, true
		}(i)
	}
	wg.Wait()
	if err := c.canceled(); err != nil {
		return nil, err
	}
	var out []Session
	for i := range sessions {
		if keep[i] {
			out = append(out, sessions[i])
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified.After(out[j].Modified) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// latest returns the newest of the given times.
func latest(times ...time.Time) time.Time {
	var best time.Time
	for _, t := range times {
		if t.After(best) {
			best = t
		}
	}
	return best
}

func modTime(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}
