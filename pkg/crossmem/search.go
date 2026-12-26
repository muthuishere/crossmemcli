package crossmem

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// SearchOptions selects what Search looks through. Only questions and answers
// are searched, never tool output or thinking: that is about 1% of the bytes in
// a session store and nearly all of its signal.
type SearchOptions struct {
	// Query is the words to find. Every word must appear (case-insensitive)
	// in a turn's question or answer.
	Query string
	// Provider is one of Providers(), or "" / "all" for every tool.
	Provider string
	// CWD limits the search to sessions for this folder (and its other git
	// worktrees). Empty searches every folder: a global search.
	CWD string
	// Since drops sessions not modified within this duration; 0 keeps all.
	Since time.Duration
	// Limit caps the hits returned; 0 means 20.
	Limit int
	// IncludeCurrent keeps the session this process runs inside.
	IncludeCurrent bool
	// SkipLinkedWorktrees confines CWD matching to the folder itself.
	SkipLinkedWorktrees bool
}

// Hit is one matching question/answer turn. Ref loads the whole session.
type Hit struct {
	Provider  string `json:"provider"`
	Ref       string `json:"ref"`
	SessionID string `json:"sessionId,omitempty"`
	Folder    string `json:"folder,omitempty"`
	Time      string `json:"time,omitempty"`
	// In is "question" or "answer": where the best match was found.
	In      string `json:"in"`
	Snippet string `json:"snippet"`
	// Question is the turn's question, shortened, so a hit is recognisable.
	Question string `json:"question,omitempty"`
	Score    int    `json:"score"`
}

// Search finds question/answer turns matching opts.Query across every agent's
// sessions, drops duplicates (the same turn resumed or copied between tools),
// and redacts secrets from what it returns.
func (c *Client) Search(ctx context.Context, opts SearchOptions) ([]Hit, error) {
	return c.with(ctx).search(opts)
}

func (c *Client) search(opts SearchOptions) ([]Hit, error) {
	terms := strings.Fields(strings.ToLower(opts.Query))
	if len(terms) == 0 {
		return nil, errors.New("search: give at least one word to look for")
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 20
	}
	sessions, err := c.listSessions(ListOptions{
		Provider:            opts.Provider,
		CWD:                 opts.CWD,
		Limit:               allSessionsLimit,
		IncludeCurrent:      opts.IncludeCurrent,
		SkipLinkedWorktrees: opts.SkipLinkedWorktrees,
		IncludeSubagents:    true,
	})
	if err != nil {
		return nil, err
	}
	if opts.Since > 0 {
		cutoff := time.Now().Add(-opts.Since)
		kept := sessions[:0]
		for _, s := range sessions {
			if s.Modified.After(cutoff) {
				kept = append(kept, s)
			}
		}
		sessions = kept
	}

	workers := runtime.GOMAXPROCS(0) * 4
	if workers < 8 {
		workers = 8
	}
	sem := make(chan struct{}, workers)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		seen = map[string]bool{}
		hits []Hit
	)
	for i := range sessions {
		session := sessions[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if c.canceled() != nil {
				return
			}
			for _, qa := range c.sessionQA(session) {
				hit, ok := matchTurn(qa, terms)
				if !ok {
					continue
				}
				key := turnKey(qa)
				mu.Lock()
				dup := seen[key]
				seen[key] = true
				mu.Unlock()
				if dup {
					continue
				}
				hit.Provider, hit.Ref, hit.SessionID = session.Provider, session.Ref, session.ID
				if hit.Folder == "" {
					hit.Folder = session.Workspace
				}
				mu.Lock()
				hits = append(hits, hit)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := c.canceled(); err != nil {
		return nil, err
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Time > hits[j].Time
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// matchTurn reports whether every term occurs in the turn's question or answer.
func matchTurn(qa QARecord, terms []string) (Hit, bool) {
	q, a := strings.ToLower(qa.Q), strings.ToLower(qa.A)
	score := 0
	for _, t := range terms {
		inQ, inA := strings.Count(q, t), strings.Count(a, t)
		if inQ+inA == 0 {
			return Hit{}, false
		}
		score += inQ*3 + inA
	}
	in, text, lower := "answer", qa.A, a
	if strings.Contains(q, terms[0]) {
		in, text, lower = "question", qa.Q, q
	}
	return Hit{
		Folder:   qa.Folder,
		Time:     qa.Time,
		In:       in,
		Snippet:  RedactSecrets(snippetAround(text, lower, terms[0], 160)),
		Question: RedactSecrets(shorten(qa.Q, 120)),
		Score:    score,
	}, true
}

func turnKey(qa QARecord) string {
	sum := sha1.Sum([]byte(strings.Join(strings.Fields(qa.Q), " ") + "\x00" + strings.Join(strings.Fields(qa.A), " ")))
	return hex.EncodeToString(sum[:])
}

func shorten(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// snippetAround returns about width runes of text centred on the first
// occurrence of term, on one line.
func snippetAround(text, lower, term string, width int) string {
	r := []rune(text)
	idx := strings.Index(lower, term)
	pos := 0
	if idx >= 0 && len([]rune(lower)) == len(r) {
		pos = len([]rune(lower[:idx]))
	}
	start := pos - width/3
	if start < 0 {
		start = 0
	}
	end := start + width
	if end > len(r) {
		end = len(r)
	}
	out := strings.Join(strings.Fields(string(r[start:end])), " ")
	if start > 0 {
		out = "…" + out
	}
	if end < len(r) {
		out += "…"
	}
	return out
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(-----END [A-Z ]*PRIVATE KEY-----|$)`),
	regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|xox[abprs]-[A-Za-z0-9-]{10,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})`),
	regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{16,}`),
	regexp.MustCompile(`(?i)([A-Za-z0-9_]*(?:api[_-]?key|secret|token|passw(?:or)?d|pwd|credential)[A-Za-z0-9_]*\s*["']?\s*[:=]\s*["']?)[^\s"',;]{6,}`),
}

// RedactSecrets hides keys, tokens and passwords in text. It is deliberately
// aggressive: a search hit is a pointer, not the place to read a credential.
func RedactSecrets(text string) string {
	text = secretPatterns[0].ReplaceAllString(text, "[REDACTED]")
	text = secretPatterns[1].ReplaceAllString(text, "[REDACTED]")
	text = secretPatterns[2].ReplaceAllString(text, "${1}[REDACTED]")
	text = secretPatterns[3].ReplaceAllString(text, "${1}[REDACTED]")
	return text
}
