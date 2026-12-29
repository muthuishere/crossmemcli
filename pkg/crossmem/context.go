package crossmem

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// briefPreviewChars is the default per-session budget of cleaned conversation
	// fed to the agent to synthesize a persona + decisions brief. fullPreviewChars
	// is the larger, more verbatim budget used with --full.
	briefPreviewChars = 9000
	fullPreviewChars  = 24000
	previewLines      = 4000
	// previewWorkers bounds concurrent transcript reads: fast, without
	// tripping "too many open files" or holding many large lines at once.
	previewWorkers = 8
)

// buildContext renders a bundle of the most recent sessions matching the folder.
// crossmem is deterministic plumbing: it finds the sessions and emits their
// conversation. Deciding what to keep, skip, or treat as noise is the consuming
// agent's job (see the crossmem-loader skill).
func (c *Client) buildContext(opts ListOptions) (string, error) {
	sessions, err := c.listSessions(opts)
	if err != nil {
		return "", err
	}
	maxChars := briefPreviewChars
	if opts.Full {
		maxChars = fullPreviewChars
	}
	bodies := c.computePreviews(sessions, maxChars)
	return renderBundle(sessions, bodies, opts), nil
}

// BuildSessionContext renders a bundle for one specific session the user picked
// from a list. ref is the uniform handle: a transcript file path for the JSONL
// tools, or "devin:<id>" for the SQLite-backed Devin store.
// providerForPath names the provider that owns a transcript file. The store
// roots this client actually lists from decide first, so a Ref from List always
// resolves back — including stores relocated by $CLAUDE_CONFIG_DIR / $CODEX_HOME
// or a config override, whose paths do not contain "/.claude/" or "/.codex/".
func (c *Client) providerForPath(path string) string {
	for _, root := range c.providerRoots("all") {
		if sameOrChild(path, root.Path) {
			return root.Provider
		}
	}
	return inferProvider(path, "")
}

// resolveRef turns a handle from List into its Session: "devin:<id>",
// "opencode:<id>", "copilot-cli:<id>", "agy:<id>", or a transcript file path.
func (c *Client) resolveRef(ref string) (Session, error) {
	var session Session
	if id, ok := strings.CutPrefix(ref, "devin:"); ok {
		s, err := c.loadDevinSession(id)
		if err != nil {
			return Session{}, err
		}
		session = s
	} else if id, ok := strings.CutPrefix(ref, "opencode:"); ok {
		s, err := c.loadOpenCodeSession(id)
		if err != nil {
			return Session{}, err
		}
		session = s
	} else if id, ok := strings.CutPrefix(ref, "agy:"); ok {
		s, err := c.loadAgySession(id)
		if err != nil {
			return Session{}, err
		}
		session = s
	} else if id, ok := strings.CutPrefix(ref, "copilot-cli:"); ok {
		s, err := c.loadCopilotCLISession(id)
		if err != nil {
			return Session{}, err
		}
		session = s
	} else if id, ok := strings.CutPrefix(ref, "antigravity:"); ok {
		s, err := c.loadAgySession(id)
		if err != nil {
			return Session{}, err
		}
		session = s
	} else if src, id, ok := sourceForRef(ref); ok {
		s, err := src.load(c, id)
		if err != nil {
			return Session{}, err
		}
		session = s
	} else {
		abs, err := filepath.Abs(expandHome(ref))
		if err != nil {
			return Session{}, err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return Session{}, err
		}
		provider := c.providerForPath(abs)
		if provider == "unknown" {
			return Session{}, fmt.Errorf("unrecognized session path: %s", abs)
		}
		title, scwd := c.readJSONLMeta(abs, provider)
		workspace := scwd
		if workspace == "" {
			workspace = c.inferWorkspace(abs, provider)
		}
		session = Session{Provider: provider, Path: abs, Bytes: info.Size(), Modified: info.ModTime(), Workspace: workspace, Title: title}
	}
	return session, nil
}

func (c *Client) buildSessionContext(ref string, cwd string, full bool) (string, error) {
	session, err := c.resolveRef(ref)
	if err != nil {
		return "", err
	}
	maxChars := briefPreviewChars
	if full {
		maxChars = fullPreviewChars
	}
	body := c.computePreviews([]Session{session}, maxChars)[0]
	return renderBundle([]Session{session}, []string{body}, ListOptions{Provider: session.Provider, CWD: cwd, Full: full}), nil
}

// computePreviews extracts each session's cleaned conversation concurrently.
func (c *Client) computePreviews(sessions []Session, maxChars int) []string {
	out := make([]string, len(sessions))
	sem := make(chan struct{}, previewWorkers)
	var wg sync.WaitGroup
	for i := range sessions {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			s := sessions[i]
			switch s.Provider {
			case "devin":
				out[i] = c.devinPreview(s.ID, maxChars)
			case "opencode":
				out[i] = c.openCodePreview(s.ID, maxChars)
			case "agy":
				out[i] = c.agyPreview(s.ID, maxChars)
			case "copilot-cli":
				out[i] = c.copilotCLIPreview(s.ID, maxChars)
			case "grok", "kimi", "gemini":
				out[i] = c.eventsPreview(s, maxChars)
			default:
				out[i] = c.jsonlPreview(s.Path, s.Provider, maxChars, previewLines)
			}
		}(i)
	}
	wg.Wait()
	return out
}

func renderBundle(sessions []Session, bodies []string, opts ListOptions) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# CrossMem Context Bundle\n\n")
	// A generated-at stamp makes every run differ, which would make the files
	// `update` writes churn on each invocation. Callers that persist the bundle
	// ask for the deterministic form; the file's mtime records when it was made.
	if !opts.Deterministic {
		fmt.Fprintf(&b, "Generated: %s\n", time.Now().UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "Searched: %s\n", searchedProviders(opts.Provider))
	if opts.CWD != "" {
		fmt.Fprintf(&b, "Folder: %s\n", expandHome(opts.CWD))
	} else {
		fmt.Fprintf(&b, "Folder: auto-discovered\n")
	}
	mode := "summary"
	if opts.Full {
		mode = "full"
	}
	fmt.Fprintf(&b, "Mode: %s\n", mode)
	fmt.Fprintf(&b, "Sessions: %d\n\n", len(sessions))

	for i, session := range sessions {
		fmt.Fprintf(&b, "## %s: %s\n\n", session.Provider, titleOrBase(session))
		fmt.Fprintf(&b, "- Modified: %s\n", session.Modified.Format(time.RFC3339))
		if session.Workspace != "" {
			fmt.Fprintf(&b, "- Workspace: `%s`\n", session.Workspace)
		}
		fmt.Fprintln(&b)
		if strings.TrimSpace(bodies[i]) == "" {
			fmt.Fprintln(&b, "_No readable text extracted._")
		} else {
			fmt.Fprintln(&b, bodies[i])
		}
		fmt.Fprintln(&b)
	}
	return strings.TrimSpace(b.String()) + "\n"
}

// searchedProviders names the stores that were searched, so it's clear every
// tool (including Copilot) was covered.
func searchedProviders(provider string) string {
	if provider == "" || provider == "all" {
		return strings.Join(Providers(), ", ")
	}
	return provider
}

func titleOrBase(session Session) string {
	if session.Title != "" {
		return session.Title
	}
	if session.ID != "" {
		return session.ID
	}
	return session.Path
}

func (c *Client) jsonlPreview(path string, provider string, maxChars int, maxLines int) string {
	file, err := withRetry(c.log, "open jsonl preview "+path, func() (*os.File, error) {
		return os.Open(path)
	})
	if err != nil {
		c.log.debugf("jsonl preview path=%q provider=%s err=%q", path, provider, err)
		return ""
	}
	defer file.Close()

	// Keep the text of the last maxLines lines, not the lines: a line can be
	// megabytes of tool output that the preview never shows.
	ring := newPreviewRing(maxLines, maxChars)
	st := &readStats{}
	maxLine := c.plan().MaxLine
	skipped, err := eachLine(file, maxLine, func(line []byte) {
		ring.add(extractJSONLText(line, provider))
	})
	st.longLines.Add(int64(skipped))
	if err != nil {
		c.log.debugf("jsonl preview read path=%q err=%q", path, err)
		st.unreadable.Add(1)
	}
	c.report(st, maxLine, 0)

	return ring.preview("\n\n")
}

// manyChunks is when fitPreview starts capping each chunk to a share of the
// budget.
const manyChunks = 6

// previewRing holds what fitPreview needs of the chunks in the last maxLines
// lines, so memory follows the preview size and not the transcript size.
type previewRing struct {
	maxChars int
	lines    []ringChunk // each capped to its share of the budget
	seen     int
	// recent are the last chunks in longer form, for a window with too few
	// chunks to be capped.
	recent []ringRecent
}

type ringChunk struct {
	head string
	n    int // length of the whole chunk
}

type ringRecent struct {
	line int
	text string
}

func newPreviewRing(maxLines, maxChars int) *previewRing {
	return &previewRing{maxChars: maxChars, lines: make([]ringChunk, maxLines)}
}

func (r *previewRing) add(chunk string) {
	at := r.seen % len(r.lines)
	r.seen++
	share := r.maxChars / manyChunks
	head := chunk
	if len(head) > share {
		head = strings.Clone(head[:share])
	}
	r.lines[at] = ringChunk{head, len(chunk)}
	if chunk == "" {
		return
	}
	// Both ends are enough: no preview takes more than maxChars from either.
	if len(chunk) > 2*r.maxChars {
		chunk = chunk[:r.maxChars] + chunk[len(chunk)-r.maxChars:]
	}
	r.recent = append(r.recent, ringRecent{r.seen - 1, chunk})
	if len(r.recent) > manyChunks {
		r.recent = append(r.recent[:0], r.recent[1:]...)
	}
}

func (r *previewRing) preview(separator string) string {
	if r.maxChars <= 0 {
		return ""
	}
	first := max(0, r.seen-len(r.lines))
	share := r.maxChars / manyChunks
	var chunks []string
	for i := first; i < r.seen; i++ {
		c := r.lines[i%len(r.lines)]
		switch {
		case c.n == 0:
		case share > 0 && c.n > share:
			chunks = append(chunks, condensed(c.head, c.n-share))
		default:
			chunks = append(chunks, c.head)
		}
	}
	if len(chunks) >= manyChunks {
		return joinPreview(chunks, separator, r.maxChars)
	}
	chunks = chunks[:0]
	for _, c := range r.recent {
		if c.line >= first {
			chunks = append(chunks, c.text)
		}
	}
	return fitPreview(chunks, separator, r.maxChars)
}

func extractJSONLText(raw []byte, provider string) string {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	return extractObject(obj, provider)
}

func extractObject(obj map[string]any, provider string) string {
	switch {
	case provider == "codex":
		return extractCodex(obj)
	case provider == "claude":
		return extractClaude(obj)
	case provider == "karya":
		return extractKarya(obj)
	// Copilot in VS Code stores chat in the VS Code chat journal format.
	case isVSCodeChat(provider):
		return extractCopilot(obj)
	default:
		return ""
	}
}

func extractCodex(obj map[string]any) string {
	payload, _ := obj["payload"].(map[string]any)
	if obj["type"] == "event_msg" && payload["type"] == "user_message" {
		return roleText("user", stringValue(payload["message"]))
	}
	if obj["type"] != "response_item" || payload["type"] != "message" {
		return ""
	}
	role := stringValue(payload["role"])
	if role != "user" && role != "assistant" {
		return ""
	}
	return roleText(role, contentText(payload["content"]))
}

func extractClaude(obj map[string]any) string {
	if obj["type"] == "ai-title" {
		return roleText("title", stringValue(obj["aiTitle"]))
	}
	typ := stringValue(obj["type"])
	if typ != "user" && typ != "assistant" {
		return ""
	}
	msg, _ := obj["message"].(map[string]any)
	return roleText(typ, contentText(msg["content"]))
}

func extractCopilot(obj map[string]any) string {
	typ := stringValue(obj["type"])
	data, _ := obj["data"].(map[string]any)
	if typ == "user.message" {
		return roleText("user", stringValue(data["content"]))
	}
	if typ == "assistant.message" {
		return roleText("assistant", stringValue(data["content"]))
	}

	// VS Code chatSessions journal format. A kind:0 line is a snapshot whose
	// v.requests may hold turns; the conversation usually accumulates across
	// kind:2 append lines (k == ["requests"], v is the appended request(s)).
	// Pull the requests from whichever this line carries.
	var requests []any
	if kind, ok := obj["kind"].(float64); ok {
		switch kind {
		case 0:
			if v, ok := obj["v"].(map[string]any); ok {
				requests, _ = v["requests"].([]any)
			}
		case 2:
			if keyPath, ok := obj["k"].([]any); ok && len(keyPath) >= 1 && stringValue(keyPath[0]) == "requests" {
				switch v := obj["v"].(type) {
				case []any:
					requests = v
				case map[string]any:
					requests = []any{v}
				}
			}
		}
	}

	var chunks []string
	for _, item := range requests {
		req, _ := item.(map[string]any)
		if req == nil {
			continue
		}
		if msg, ok := req["message"].(map[string]any); ok {
			if text := roleText("user", stringValue(msg["text"])); text != "" {
				chunks = append(chunks, text)
			}
		}
		if text := roleText("assistant", copilotResponseText(req)); text != "" {
			chunks = append(chunks, text)
		}
	}
	return strings.Join(chunks, "\n")
}

// copilotResponseText pulls the assistant reply from a Copilot request. Current
// VS Code builds store it as response[].value markdown fragments; older builds
// used responseMarkdownInfo.markdown (a string).
func copilotResponseText(req map[string]any) string {
	if resp, ok := req["response"].([]any); ok {
		var parts []string
		for _, item := range resp {
			if m, ok := item.(map[string]any); ok {
				if v := stringValue(m["value"]); v != "" {
					parts = append(parts, v)
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "")
		}
	}
	if info, ok := req["responseMarkdownInfo"].(map[string]any); ok {
		return stringValue(info["markdown"])
	}
	return ""
}

func (c *Client) devinPreview(sessionID string, maxChars int) string {
	if sessionID == "" {
		return ""
	}
	dbPath := c.devinDB()
	if dbPath == "" {
		return ""
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(250)")
	if err != nil {
		c.log.debugf("devin preview open db=%q err=%q", dbPath, err)
		return ""
	}
	defer db.Close()

	rows, err := withRetry(c.log, "query devin preview", func() (*sql.Rows, error) {
		return db.Query(`select chat_message from message_nodes where session_id = ? order by node_id desc limit 24`, sessionID)
	})
	if err != nil {
		c.log.debugf("devin preview query session=%q err=%q", sessionID, err)
		return ""
	}
	defer rows.Close()

	var raws []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err == nil {
			raws = append(raws, raw)
		}
	}
	var chunks []string
	seen := map[string]bool{}
	for _, raw := range raws {
		text := extractDevin(raw)
		if text == "" || seen[text] {
			continue
		}
		seen[text] = true
		chunks = append(chunks, text)
	}
	return fitPreview(chunks, "\n\n", maxChars)
}

func extractDevin(raw string) string {
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return ""
	}
	role := stringValue(obj["role"])
	if role != "user" && role != "assistant" {
		return ""
	}
	return roleText(role, stringValue(obj["content"]))
}

func contentText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []any:
		parts := make([]string, 0, len(typed))
		for _, item := range typed {
			switch part := item.(type) {
			case string:
				parts = append(parts, part)
			case map[string]any:
				if part["type"] == "text" || part["type"] == "input_text" || part["type"] == "output_text" || part["type"] == "tool_result" {
					parts = append(parts, stringValue(part["text"]))
					parts = append(parts, stringValue(part["content"]))
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func roleText(role string, text string) string {
	text = normalize(text)
	if text == "" {
		return ""
	}
	return role + ": " + text
}

func stringValue(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func normalize(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// fitPreview assembles conversation chunks into a preview no longer than
// maxChars. Resuming needs the END of a session — where the work stopped — so
// when the conversation does not fit, keep the opening (which states the goal)
// and the most recent turns, and elide the middle. Truncating from the head
// alone spends the whole budget on the first few turns and never reaches the
// current state, which is the one thing a resuming agent has to know.
func fitPreview(chunks []string, separator string, maxChars int) string {
	if maxChars <= 0 || len(chunks) == 0 {
		return ""
	}
	// A single pasted file can be longer than the whole budget. Cap each turn
	// so one paste cannot crowd out the conversation around it — but only once
	// there are enough turns for the trade to be worth making.
	if len(chunks) >= manyChunks {
		capped := make([]string, 0, len(chunks))
		for _, chunk := range chunks {
			capped = append(capped, condenseChunk(chunk, maxChars/manyChunks))
		}
		chunks = capped
	}
	return joinPreview(chunks, separator, maxChars)
}

// joinPreview joins chunks that are already capped, eliding the middle.
func joinPreview(chunks []string, separator string, maxChars int) string {
	joined := strings.Join(chunks, separator)
	if len(joined) <= maxChars {
		return joined
	}

	const elision = "\n\n[... middle of the session elided; the opening and the most recent turns are kept ...]\n\n"
	if maxChars <= len(elision) {
		return truncate(joined, maxChars)
	}
	headBudget := (maxChars - len(elision)) * 3 / 10
	tailBudget := maxChars - len(elision) - headBudget
	head := snapForward(joined[:headBudget])
	tail := snapBackward(joined[len(joined)-tailBudget:])
	return strings.TrimSpace(head) + elision + strings.TrimSpace(tail)
}

// condenseChunk caps one turn, marking how much was dropped so the agent knows
// it is looking at an excerpt rather than a complete message.
func condenseChunk(chunk string, max int) string {
	if max <= 0 || len(chunk) <= max {
		return chunk
	}
	return condensed(chunk[:max], len(chunk)-max)
}

func condensed(head string, trimmed int) string {
	return strings.TrimSpace(head) + fmt.Sprintf(" ...[%d chars trimmed]", trimmed)
}

// snapForward and snapBackward move a cut to the nearest line boundary so a
// slice does not begin or end mid-word, when one is close enough to be worth it.
func snapForward(text string) string {
	if i := strings.LastIndex(text, "\n"); i > len(text)/2 {
		return text[:i]
	}
	return text
}

func snapBackward(text string) string {
	if i := strings.Index(text, "\n"); i >= 0 && i < len(text)/2 {
		return text[i+1:]
	}
	return text
}

func truncate(text string, max int) string {
	if len(text) <= max {
		return text
	}
	return strings.TrimSpace(text[:max]) + "..."
}
