package crossmem

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Grok CLI (xAI) keeps one directory per session under ~/.grok/sessions,
// grouped by the URL-encoded working directory:
//
//	~/.grok/sessions/<%2F-encoded cwd>/<session-id>/
//	    summary.json         id, cwd, title, created/updated times
//	    chat_history.jsonl   the model-facing transcript (system, user,
//	                         reasoning, assistant + tool_calls, tool_result)
//	    rewind_points.jsonl  one line per prompt: prompt_index + created_at
//
// chat_history lines carry no timestamps; a user turn's time comes from the
// rewind point with the same prompt_index. The harness wraps what the person
// typed in <user_query>…</user_query> and injects <user_info> / system-reminder
// turns (marked synthetic_reason) around it, which are not questions. Long
// sessions are compacted: the turns before the compaction survive only as the
// summary Grok keeps in chat_history, so they export as that summary.
// ~/.grok also holds auth.json and config files; only the sessions folder is
// declared as the store, so nothing beside it is ever read.
var grokSource = sessionSource{
	provider: "grok",
	list:     (*Client).listGrok,
	load:     (*Client).loadGrokSession,
	events:   (*Client).grokEvents,
}

func (c *Client) grokRoots() []string {
	return c.storePaths("grok", "sessions")
}

func (c *Client) listGrok(limit int, folders []string, _ bool) ([]Session, error) {
	var dirs []string
	for _, root := range c.grokRoots() {
		matches, _ := filepath.Glob(filepath.Join(root, "*", "*", "chat_history.jsonl"))
		for _, m := range matches {
			dirs = append(dirs, filepath.Dir(m))
		}
	}
	return c.listDirSessions(dirs, limit, folders, c.readGrokSession)
}

type grokSummary struct {
	Info struct {
		ID  string `json:"id"`
		Cwd string `json:"cwd"`
	} `json:"info"`
	SessionSummary string `json:"session_summary"`
	GeneratedTitle string `json:"generated_title"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
	LastActiveAt   string `json:"last_active_at"`
}

func (c *Client) readGrokSession(dir string) (Session, bool) {
	history := filepath.Join(dir, "chat_history.jsonl")
	info, err := os.Stat(history)
	if err != nil {
		return Session{}, false
	}
	var sum grokSummary
	if data, err := os.ReadFile(filepath.Join(dir, "summary.json")); err == nil {
		_ = json.Unmarshal(data, &sum)
	}
	id := sum.Info.ID
	if id == "" {
		id = filepath.Base(dir)
	}
	cwd := sum.Info.Cwd
	if cwd == "" {
		if decoded, err := url.PathUnescape(filepath.Base(filepath.Dir(dir))); err == nil {
			cwd = decoded
		}
	}
	title := sum.GeneratedTitle
	if title == "" {
		title = sum.SessionSummary
	}
	return Session{
		Provider:  "grok",
		ID:        id,
		Ref:       "grok:" + id,
		Path:      history,
		Bytes:     info.Size(),
		Modified:  latest(parseStamp(sum.LastActiveAt), parseStamp(sum.UpdatedAt), info.ModTime()),
		Workspace: cwd,
		Title:     strings.TrimSpace(title),
		created:   parseStamp(sum.CreatedAt),
	}, true
}

func (c *Client) loadGrokSession(id string) (Session, error) {
	if !safeRefID(id) {
		return Session{}, fmt.Errorf("grok session %q: invalid id", id)
	}
	for _, root := range c.grokRoots() {
		matches, _ := filepath.Glob(filepath.Join(root, "*", id, "chat_history.jsonl"))
		for _, m := range matches {
			if s, ok := c.readGrokSession(filepath.Dir(m)); ok {
				return s, nil
			}
		}
	}
	return Session{}, fmt.Errorf("grok session %q not found", id)
}

// safeRefID rejects ids that could escape the store directory or act as a
// glob pattern when spliced into a path.
func safeRefID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/\\*?[")
}

type grokLine struct {
	Type            string          `json:"type"`
	Content         json.RawMessage `json:"content"`
	SyntheticReason string          `json:"synthetic_reason"`
	PromptIndex     *int            `json:"prompt_index"`
	ToolCalls       []struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"tool_calls"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
}

var grokUserQuery = regexp.MustCompile(`(?s)<user_query>\s*(.*?)\s*</user_query>`)

func (c *Client) grokEvents(session Session, textOnly bool) []event {
	data, err := withRetry(c.log, "read grok history "+session.Path, func() ([]byte, error) {
		return os.ReadFile(session.Path)
	})
	if err != nil {
		c.log.debugf("grok events path=%q err=%q", session.Path, err)
		return nil
	}
	promptTimes := grokPromptTimes(filepath.Join(filepath.Dir(session.Path), "rewind_points.jsonl"))
	var events []event
	for len(data) > 0 {
		line, rest, _ := bytes.Cut(data, []byte("\n"))
		data = rest
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		// Tool results carry whole files and base64 screenshots; a text-only
		// read skips them before decoding.
		if textOnly && (bytes.HasPrefix(line, []byte(`{"type":"tool_result"`)) || bytes.HasPrefix(line, []byte(`{"type":"reasoning"`))) {
			continue
		}
		var obj grokLine
		if json.Unmarshal(line, &obj) != nil {
			continue
		}
		switch obj.Type {
		case "user":
			if obj.SyntheticReason != "" {
				continue
			}
			var at time.Time
			if obj.PromptIndex != nil {
				at = promptTimes[*obj.PromptIndex]
			}
			for _, text := range grokUserTexts(obj.Content) {
				events = append(events, event{kind: "user", text: text, at: at})
			}
		case "assistant":
			if text := strings.TrimSpace(rawString(obj.Content)); text != "" && !isJSONNull(obj.Content) {
				events = append(events, event{kind: "assistant", text: text})
			}
			if !textOnly {
				for _, call := range obj.ToolCalls {
					events = append(events, event{kind: "tool", name: call.Name, text: call.Arguments})
				}
			}
		case "reasoning":
			if textOnly {
				continue
			}
			var parts []string
			for _, s := range obj.Summary {
				if t := strings.TrimSpace(s.Text); t != "" {
					parts = append(parts, t)
				}
			}
			if len(parts) > 0 {
				events = append(events, event{kind: "thinking", text: strings.Join(parts, "\n")})
			}
		case "tool_result":
			if textOnly {
				continue
			}
			if text := strings.TrimSpace(rawString(obj.Content)); text != "" {
				events = append(events, event{kind: "tool", name: "result", text: text})
			}
		}
	}
	return events
}

// grokUserTexts pulls what the person typed out of one user turn: the inside
// of <user_query> when the harness wrapped it, otherwise the plain text, minus
// the injected <user_info> / system-reminder blocks.
func grokUserTexts(raw json.RawMessage) []string {
	var texts []string
	for _, ev := range contentEvents("user", raw, time.Time{}) {
		if matches := grokUserQuery.FindAllStringSubmatch(ev.text, -1); len(matches) > 0 {
			for _, m := range matches {
				if t := strings.TrimSpace(m[1]); t != "" && !isSyntheticText(t) {
					texts = append(texts, t)
				}
			}
			continue
		}
		if strings.HasPrefix(ev.text, "<user_info>") || isSyntheticText(ev.text) {
			continue
		}
		texts = append(texts, ev.text)
	}
	return texts
}

// grokPromptTimes maps each prompt_index to the time the prompt was sent.
func grokPromptTimes(path string) map[int]time.Time {
	times := map[int]time.Time{}
	data, err := os.ReadFile(path)
	if err != nil {
		return times
	}
	for len(data) > 0 {
		line, rest, _ := bytes.Cut(data, []byte("\n"))
		data = rest
		var rp struct {
			PromptIndex *int   `json:"prompt_index"`
			CreatedAt   string `json:"created_at"`
		}
		if json.Unmarshal(line, &rp) != nil || rp.PromptIndex == nil {
			continue
		}
		if t := parseStamp(rp.CreatedAt); !t.IsZero() {
			times[*rp.PromptIndex] = t
		}
	}
	return times
}

func isJSONNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}
