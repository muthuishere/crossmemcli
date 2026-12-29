package crossmem

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// sessionSource is a provider whose sessions are read through one uniform
// shape: list them, load one by id, and stream one's conversational events.
// Grok, Kimi Code and the Gemini CLI keep stores that are neither one JSONL file
// per session nor a SQLite layout, so each declares a source here and the
// preview, question and export paths are derived from its events.
//
// Every source hands out refs of the form "<provider>:<id>".
type sessionSource struct {
	provider string
	list     func(c *Client, limit int, folders []string) ([]Session, error)
	load     func(c *Client, id string) (Session, error)
	// events streams the session's turns in order. textOnly asks for user and
	// assistant text, so tool traffic is skipped where the store allows it.
	events func(c *Client, session Session, textOnly bool, maxLine int, st *readStats, emit func(event))
}

var sessionSources = []sessionSource{grokSource, kimiSource, geminiSource}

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

// canonicalProvider maps the other names a tool goes by to the one crossmem
// uses, so the same store is never read twice.
func canonicalProvider(name string) string {
	if name == "antigravity" {
		return "agy"
	}
	return name
}

// safeRefID rejects ids that could escape the store directory or act as a glob
// pattern when spliced into a path.
func safeRefID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/\\*?[")
}

// eventsPreview renders a session from its events: one "role: text" chunk per
// user or assistant turn, keeping only what the preview can show.
func (c *Client) eventsPreview(session Session, maxChars int) string {
	ring := newPreviewRing(previewLines, maxChars)
	plan, st := c.plan(), &readStats{}
	c.eachEvent(session, true, plan.MaxLine, st, func(e event) {
		if e.kind == "user" || e.kind == "assistant" {
			if text := roleText(e.kind, e.text); text != "" {
				ring.add(text)
			}
		}
	})
	c.report(st, plan.MaxLine, plan.MaxTurn)
	return ring.preview("\n")
}

// eventsQuestions is the first and last thing the user asked.
func (c *Client) eventsQuestions(session Session) (string, string) {
	first, last := "", ""
	c.eachEvent(session, true, c.plan().MaxLine, &readStats{}, func(e event) {
		if e.kind != "user" || e.text == "" {
			return
		}
		// The caller shortens them; do not pin a huge prompt meanwhile.
		text := strings.Clone(truncate(e.text, questionChars))
		if first == "" {
			first = text
		}
		last = text
	})
	return first, last
}

// eachFileLine streams the lines of a transcript, none longer than maxLine.
func (c *Client) eachFileLine(path string, maxLine int, st *readStats, fn func(line []byte)) {
	file, err := withRetry(c.log, "open "+path, func() (*os.File, error) {
		return os.Open(path)
	})
	if err != nil {
		c.log.debugf("open path=%q err=%q", path, err)
		st.unreadable.Add(1)
		return
	}
	defer file.Close()
	skipped, err := eachLine(file, maxLine, func(line []byte) {
		// Two more for the line ending eachLine trims and counts.
		raise(&st.longest, len(line)+2)
		if c.canceled() == nil {
			fn(line)
		}
	})
	if skipped > 0 {
		c.log.debugf("read path=%q skipped_long_lines=%d max_line=%d", path, skipped, maxLine)
		st.longLines.Add(int64(skipped))
	}
	if err != nil {
		c.log.debugf("read path=%q err=%q", path, err)
		st.unreadable.Add(1)
	}
}

// globSessions is filepath.Glob under a root whose own name may hold pattern
// characters.
func globSessions(root string, pattern string) []string {
	matches, err := fs.Glob(os.DirFS(root), pattern)
	if err != nil {
		return nil
	}
	for i, m := range matches {
		matches[i] = filepath.Join(root, filepath.FromSlash(m))
	}
	return matches
}

// listDirSessions reads the metadata of each candidate concurrently and keeps
// the newest sessions that match the folder filter.
func (c *Client) listDirSessions(paths []string, limit int, folders []string, read func(path string) (Session, bool)) ([]Session, error) {
	sessions := make([]Session, len(paths))
	keep := make([]bool, len(paths))
	sem := make(chan struct{}, previewWorkers)
	var wg sync.WaitGroup
	for i := range paths {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer func() { <-sem; wg.Done() }()
			if c.canceled() != nil {
				return
			}
			s, ok := read(paths[i])
			if ok && (len(folders) == 0 || matchesAnyFolder(s.Workspace, folders)) {
				sessions[i], keep[i] = s, true
			}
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
