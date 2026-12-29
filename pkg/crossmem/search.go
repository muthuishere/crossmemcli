package crossmem

import (
	"context"
	"crypto/sha1"
	"errors"
	"regexp"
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
	// NoCache reads every transcript, neither using nor writing the search
	// cache. The hits are the same either way.
	NoCache bool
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

// QueryHits is the hits for one query of a multi-query search.
type QueryHits struct {
	Query string `json:"query"`
	Hits  []Hit  `json:"hits"`
}

// Search finds question/answer turns matching opts.Query across every agent's
// sessions, drops duplicates (the same turn resumed or copied between tools),
// and redacts secrets from what it returns.
func (c *Client) Search(ctx context.Context, opts SearchOptions) ([]Hit, error) {
	cc := c.with(ctx)
	if len(strings.Fields(opts.Query)) == 0 {
		return nil, errNoWords
	}
	return gated(cc, func() ([]Hit, error) { return cc.search(opts) })
}

// SearchMany runs several queries in one pass over the sessions, which costs
// about as much as one. opts.Query is ignored; opts.Limit applies per query.
func (c *Client) SearchMany(ctx context.Context, opts SearchOptions, queries []string) ([]QueryHits, error) {
	cc := c.with(ctx)
	if _, err := parseQueries(queries); err != nil {
		return nil, err
	}
	return gated(cc, func() ([]QueryHits, error) { return cc.searchMany(opts, queries) })
}

var errNoWords = errors.New("search: give at least one word to look for")

func parseQueries(queries []string) ([][]string, error) {
	terms := make([][]string, len(queries))
	for i, q := range queries {
		if terms[i] = strings.Fields(strings.ToLower(q)); len(terms[i]) == 0 {
			return nil, errNoWords
		}
	}
	if len(terms) == 0 {
		return nil, errNoWords
	}
	return terms, nil
}

func (c *Client) search(opts SearchOptions) ([]Hit, error) {
	results, err := c.searchMany(opts, []string{opts.Query})
	if err != nil {
		return nil, err
	}
	return results[0].Hits, nil
}

func (c *Client) searchMany(opts SearchOptions, queries []string) ([]QueryHits, error) {
	terms, err := parseQueries(queries)
	if err != nil {
		return nil, err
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

	collectors := make([]*collector, len(terms))
	for i := range collectors {
		collectors[i] = newCollector(limit)
	}
	plan, st := c.plan(), &readStats{}
	var cache *searchCache
	if !opts.NoCache {
		cache = c.openCache()
	}
	c.forEachSession(sessions, plan.Workers, plan.InFlight, func(index int, session Session) {
		turn := 0
		match := func(qa QARecord) {
			turn++
			q, a := strings.ToLower(qa.Q), strings.ToLower(qa.A)
			var key turnHash
			for i, words := range terms {
				score, ok := scoreTurn(q, a, words)
				if !ok {
					continue
				}
				if key == (turnHash{}) {
					key = turnKey(qa)
				}
				collectors[i].add(candidate{
					key: key, score: score, time: qa.Time,
					order: uint64(index)<<32 | uint64(uint32(turn)),
				}, func() Hit {
					hit := makeHit(qa, q, a, words[0], score)
					// A hit outlives its turn; keep none of the turn's text.
					hit.Snippet, hit.Question = strings.Clone(hit.Snippet), strings.Clone(hit.Question)
					hit.Provider, hit.Ref, hit.SessionID = session.Provider, session.Ref, session.ID
					if hit.Folder == "" {
						hit.Folder = session.Workspace
					}
					return hit
				})
			}
		}
		if cache == nil {
			c.eachQA(session, turnLite, plan, st, match)
			return
		}
		cache.eachQA(session, plan.MaxLine, plan.MaxTurn, st, func(st *readStats, emit func(QARecord)) {
			c.eachQA(session, turnLite, plan, st, emit)
		}, match)
	})
	if err := c.canceled(); err != nil {
		return nil, err
	}
	c.report(st, plan.MaxLine, plan.MaxTurn)
	if cache != nil {
		cache.finish(sessions)
	}
	results := make([]QueryHits, len(queries))
	for i, query := range queries {
		results[i] = QueryHits{Query: query, Hits: collectors[i].hits()}
	}
	return results, nil
}

// scoreTurn reports whether every term occurs in the lowercased question or
// answer, and how strongly.
func scoreTurn(q, a string, terms []string) (int, bool) {
	score := 0
	for _, t := range terms {
		inQ, inA := strings.Count(q, t), strings.Count(a, t)
		if inQ+inA == 0 {
			return 0, false
		}
		score += inQ*3 + inA
	}
	return score, true
}

// matchTurn reports whether every term occurs in the turn's question or answer.
func matchTurn(qa QARecord, terms []string) (Hit, bool) {
	q, a := strings.ToLower(qa.Q), strings.ToLower(qa.A)
	score, ok := scoreTurn(q, a, terms)
	if !ok {
		return Hit{}, false
	}
	return makeHit(qa, q, a, terms[0], score), true
}

func makeHit(qa QARecord, q, a, first string, score int) Hit {
	in, text, lower := "answer", qa.A, a
	if strings.Contains(q, first) {
		in, text, lower = "question", qa.Q, q
	}
	return Hit{
		Folder:   qa.Folder,
		Time:     qa.Time,
		In:       in,
		Snippet:  RedactSecrets(snippetAround(text, lower, first, 160)),
		Question: RedactSecrets(shorten(qa.Q, 120)),
		Score:    score,
	}
}

// candidate is what ranks a match. order is the session's place in the listing
// (newest first) and the turn's place in it.
type candidate struct {
	key   turnHash
	score int
	time  string
	order uint64
}

// before is the ranking: best score, then newest, then listing order.
func (x candidate) before(y candidate) bool {
	if x.score != y.score {
		return x.score > y.score
	}
	if x.time != y.time {
		return x.time > y.time
	}
	return x.order < y.order
}

type ranked struct {
	candidate
	hit Hit
}

// collector keeps the best hits of one query. Of identical turns the best
// ranked copy wins (the newest, then listing order), whatever order they were
// read in: a later copy can then only move a turn up, so dropping what ranks
// below the limit loses nothing. It holds the text of about 2*limit hits and a
// small rank for every other distinct match.
type collector struct {
	mu    sync.Mutex
	limit int
	first map[turnHash]candidate // best copy seen of each distinct turn
	top   map[turnHash]ranked
	worst *candidate // once pruned, nothing ranked after this can get in
}

func newCollector(limit int) *collector {
	return &collector{limit: limit, first: map[turnHash]candidate{}, top: map[turnHash]ranked{}}
}

// add offers a match; build makes its Hit and only runs if it can rank.
func (col *collector) add(c candidate, build func() Hit) {
	col.mu.Lock()
	defer col.mu.Unlock()
	if best, seen := col.first[c.key]; seen && !c.before(best) {
		return
	}
	col.first[c.key] = c
	if col.worst != nil && col.worst.before(c) {
		return
	}
	col.top[c.key] = ranked{c, build()}
	if len(col.top) > 2*col.limit+64 {
		all := col.sorted()
		for _, r := range all[col.limit:] {
			delete(col.top, r.key)
		}
		worst := all[col.limit-1].candidate
		col.worst = &worst
	}
}

func (col *collector) sorted() []ranked {
	all := make([]ranked, 0, len(col.top))
	for _, r := range col.top {
		all = append(all, r)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].before(all[j].candidate) })
	return all
}

func (col *collector) hits() []Hit {
	var hits []Hit
	for _, r := range col.sorted() {
		if len(hits) == col.limit {
			break
		}
		hits = append(hits, r.hit)
	}
	return hits
}

type turnHash [sha1.Size]byte

func turnKey(qa QARecord) turnHash {
	return sha1.Sum([]byte(strings.Join(strings.Fields(qa.Q), " ") + "\x00" + strings.Join(strings.Fields(qa.A), " ")))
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
