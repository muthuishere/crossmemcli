package crossmem

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Kimi Code CLI (Moonshot) keeps one directory per session, grouped by a
// workspace id derived from the working directory:
//
//	~/.kimi-code/sessions/wd_<name>_<hash>/session_<uuid>/
//	    state.json                 createdAt, updatedAt, title, workDir
//	    agents/main/wire.jsonl     the main agent's event log
//	    agents/<sub>/wire.jsonl    subagents (not read: part of the main work)
//
// wire.jsonl is an append-only event log. The conversation is the
// context.append_message lines (what entered the model context; only
// origin.kind "user" is the person — injections, skill activations and task
// notices are the harness) plus context.append_loop_event lines (content.part
// text/think, tool.call, tool.result). The same turns are mirrored by
// agent.message.appended in some files, so only the context.* family is read.
// Everything else — profile.bind (system prompt, model alias), usage.record,
// llm.request — is skipped without decoding. ~/.kimi-code also holds oauth/
// and credentials/; only the sessions folder is declared as the store.
var kimiSource = sessionSource{
	provider: "kimi",
	list:     (*Client).listKimi,
	load:     (*Client).loadKimiSession,
	events:   (*Client).kimiEvents,
}

func (c *Client) kimiRoots() []string {
	return c.storePaths("kimi", "sessions")
}

func (c *Client) listKimi(limit int, folders []string, _ bool) ([]Session, error) {
	var dirs []string
	for _, root := range c.kimiRoots() {
		matches, _ := filepath.Glob(filepath.Join(root, "*", "session_*", "state.json"))
		for _, m := range matches {
			dirs = append(dirs, filepath.Dir(m))
		}
	}
	return c.listDirSessions(dirs, limit, folders, c.readKimiSession)
}

// kimiState covers both state.json versions seen in real stores: v1 writes
// workDir and ISO times, v2 writes cwd and epoch-millisecond times.
type kimiState struct {
	CreatedAt     json.RawMessage `json:"createdAt"`
	UpdatedAt     json.RawMessage `json:"updatedAt"`
	Title         string          `json:"title"`
	IsCustomTitle bool            `json:"isCustomTitle"`
	WorkDir       string          `json:"workDir"`
	Cwd           string          `json:"cwd"`
}

// flexTime reads a time written either as an RFC 3339 string or as epoch
// seconds / milliseconds.
func flexTime(raw json.RawMessage) time.Time {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return parseStamp(s)
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		return unixFlexible(int64(n))
	}
	return time.Time{}
}

func (c *Client) readKimiSession(dir string) (Session, bool) {
	wire := filepath.Join(dir, "agents", "main", "wire.jsonl")
	info, err := os.Stat(wire)
	if err != nil {
		return Session{}, false
	}
	var st kimiState
	if data, err := os.ReadFile(filepath.Join(dir, "state.json")); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	title := strings.TrimSpace(st.Title)
	if title == "New Session" && !st.IsCustomTitle {
		title = ""
	}
	workspace := st.WorkDir
	if workspace == "" {
		workspace = st.Cwd
	}
	id := filepath.Base(dir)
	return Session{
		Provider:  "kimi",
		ID:        id,
		Ref:       "kimi:" + id,
		Path:      wire,
		Bytes:     info.Size(),
		Modified:  latest(flexTime(st.UpdatedAt), info.ModTime()),
		Workspace: workspace,
		Title:     title,
		created:   flexTime(st.CreatedAt),
	}, true
}

func (c *Client) loadKimiSession(id string) (Session, error) {
	if !safeRefID(id) {
		return Session{}, fmt.Errorf("kimi session %q: invalid id", id)
	}
	for _, root := range c.kimiRoots() {
		matches, _ := filepath.Glob(filepath.Join(root, "*", id, "state.json"))
		for _, m := range matches {
			if s, ok := c.readKimiSession(filepath.Dir(m)); ok {
				return s, nil
			}
		}
	}
	return Session{}, fmt.Errorf("kimi session %q not found", id)
}

type kimiLine struct {
	Type    string `json:"type"`
	Time    int64  `json:"time"`
	Message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Origin  struct {
			Kind string `json:"kind"`
		} `json:"origin"`
	} `json:"message"`
	Event struct {
		Type string `json:"type"`
		Part struct {
			Type  string `json:"type"`
			Text  string `json:"text"`
			Think string `json:"think"`
		} `json:"part"`
		Name    string          `json:"name"`
		ArgsRaw string          `json:"argsRaw"`
		Args    json.RawMessage `json:"args"`
		Result  struct {
			Output json.RawMessage `json:"output"`
		} `json:"result"`
	} `json:"event"`
}

var (
	kimiAppendMessage = []byte(`"context.append_message"`)
	kimiLoopEvent     = []byte(`"context.append_loop_event"`)
	kimiContentPart   = []byte(`"content.part"`)
)

func (c *Client) kimiEvents(session Session, textOnly bool) []event {
	data, err := withRetry(c.log, "read kimi wire "+session.Path, func() ([]byte, error) {
		return os.ReadFile(session.Path)
	})
	if err != nil {
		c.log.debugf("kimi events path=%q err=%q", session.Path, err)
		return nil
	}
	var events []event
	for len(data) > 0 {
		line, rest, _ := bytes.Cut(data, []byte("\n"))
		data = rest
		isMessage := bytes.Contains(line, kimiAppendMessage)
		if !isMessage && !bytes.Contains(line, kimiLoopEvent) {
			continue
		}
		if textOnly && !isMessage && !bytes.Contains(line, kimiContentPart) {
			continue
		}
		var obj kimiLine
		if json.Unmarshal(line, &obj) != nil {
			continue
		}
		at := unixFlexible(obj.Time)
		switch obj.Type {
		case "context.append_message":
			if obj.Message.Role != "user" || obj.Message.Origin.Kind != "user" {
				continue
			}
			events = append(events, contentEvents("user", obj.Message.Content, at)...)
		case "context.append_loop_event":
			ev := obj.Event
			switch ev.Type {
			case "content.part":
				switch ev.Part.Type {
				case "text":
					if text := strings.TrimSpace(ev.Part.Text); text != "" {
						events = append(events, event{kind: "assistant", text: text, at: at})
					}
				case "think":
					if text := strings.TrimSpace(ev.Part.Think); text != "" && !textOnly {
						events = append(events, event{kind: "thinking", text: text, at: at})
					}
				}
			case "tool.call":
				if textOnly {
					continue
				}
				args := ev.ArgsRaw
				if args == "" {
					args = rawString(ev.Args)
				}
				events = append(events, event{kind: "tool", name: ev.Name, text: args, at: at})
			case "tool.result":
				if textOnly {
					continue
				}
				if text := strings.TrimSpace(rawString(ev.Result.Output)); text != "" {
					events = append(events, event{kind: "tool", name: "result", text: text, at: at})
				}
			}
		}
	}
	return events
}
