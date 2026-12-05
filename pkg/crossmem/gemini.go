package crossmem

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The Gemini CLI keeps chats per project under ~/.gemini/tmp:
//
//	~/.gemini/tmp/<project>/.project_root          the project's real folder
//	~/.gemini/tmp/<project>/chats/session-<start>-<id8>.jsonl
//
// A chat file is a journal: a header line (sessionId, startTime, lastUpdated),
// then message records ({id, timestamp, type: "user"|"gemini"|"info"|…,
// content, thoughts, toolCalls, tokens, model}) and {"$set": …} patches. A
// message is re-appended with the same id as it updates, so the last copy of
// each id wins, in order of first appearance. Older releases wrote one
// session-*.json document with the same records under "messages"; both are
// read. tokens and model are never exported. ~/.gemini/projects.json maps a
// project folder to its <project> name, for chats written before
// .project_root existed.
var geminiSource = sessionSource{
	provider: "gemini",
	list:     (*Client).listGemini,
	load:     (*Client).loadGeminiSession,
	events:   (*Client).geminiEvents,
}

func (c *Client) geminiRoots() []string {
	return c.storePaths("gemini", "chats")
}

func (c *Client) geminiChatFiles() []string {
	var files []string
	for _, root := range c.geminiRoots() {
		for _, pattern := range []string{"session-*.jsonl", "session-*.json"} {
			matches, _ := filepath.Glob(filepath.Join(root, "*", "chats", pattern))
			files = append(files, matches...)
		}
	}
	return files
}

func (c *Client) listGemini(limit int, folders []string, _ bool) ([]Session, error) {
	return c.listDirSessions(c.geminiChatFiles(), limit, folders, c.readGeminiSession)
}

type geminiHeader struct {
	SessionID   string `json:"sessionId"`
	StartTime   string `json:"startTime"`
	LastUpdated string `json:"lastUpdated"`
	Summary     string `json:"summary"`
}

func (c *Client) readGeminiSession(path string) (Session, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return Session{}, false
	}
	head := readHead(path, 64*1024)
	if strings.HasSuffix(path, ".jsonl") {
		head, _, _ = bytes.Cut(head, []byte("\n"))
	}
	var h geminiHeader
	_ = json.Unmarshal(head, &h)
	if h.SessionID == "" && strings.HasSuffix(path, ".json") {
		// A whole-document chat larger than the head buffer: decode it all.
		if data, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(data, &h)
		}
	}
	id := h.SessionID
	if id == "" {
		base := filepath.Base(path)
		id = strings.TrimSuffix(base, filepath.Ext(base))
	}
	return Session{
		Provider:  "gemini",
		ID:        id,
		Ref:       "gemini:" + id,
		Path:      path,
		Bytes:     info.Size(),
		Modified:  latest(parseStamp(h.LastUpdated), info.ModTime()),
		Workspace: geminiProjectRoot(filepath.Dir(filepath.Dir(path))),
		Title:     strings.TrimSpace(h.Summary),
		created:   parseStamp(h.StartTime),
	}, true
}

// geminiProjectRoot is the real folder a ~/.gemini/tmp/<project> dir belongs
// to: its .project_root file, else the projects.json entry naming it.
func geminiProjectRoot(projectDir string) string {
	if data, err := os.ReadFile(filepath.Join(projectDir, ".project_root")); err == nil {
		if root := strings.TrimSpace(string(data)); root != "" {
			return root
		}
	}
	name := filepath.Base(projectDir)
	data, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(projectDir)), "projects.json"))
	if err != nil {
		return ""
	}
	var pj struct {
		Projects map[string]string `json:"projects"`
	}
	if json.Unmarshal(data, &pj) != nil {
		return ""
	}
	for folder, project := range pj.Projects {
		if project == name {
			return folder
		}
	}
	return ""
}

func readHead(path string, max int) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, max)
	n, _ := f.Read(buf)
	return buf[:n]
}

func (c *Client) loadGeminiSession(id string) (Session, error) {
	if !safeRefID(id) {
		return Session{}, fmt.Errorf("gemini session %q: invalid id", id)
	}
	for _, path := range c.geminiChatFiles() {
		base := filepath.Base(path)
		short := id
		if len(short) > 8 {
			short = short[:8]
		}
		if !strings.Contains(base, short) {
			continue
		}
		if s, ok := c.readGeminiSession(path); ok && s.ID == id {
			return s, nil
		}
	}
	return Session{}, fmt.Errorf("gemini session %q not found", id)
}

type geminiMessage struct {
	ID        string          `json:"id"`
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Content   json.RawMessage `json:"content"`
	Thoughts  []struct {
		Subject     string `json:"subject"`
		Description string `json:"description"`
	} `json:"thoughts"`
	ToolCalls []struct {
		Name          string          `json:"name"`
		Args          json.RawMessage `json:"args"`
		Result        json.RawMessage `json:"result"`
		ResultDisplay json.RawMessage `json:"resultDisplay"`
	} `json:"toolCalls"`
}

func (c *Client) geminiEvents(session Session, textOnly bool) []event {
	data, err := withRetry(c.log, "read gemini chat "+session.Path, func() ([]byte, error) {
		return os.ReadFile(session.Path)
	})
	if err != nil {
		c.log.debugf("gemini events path=%q err=%q", session.Path, err)
		return nil
	}
	var messages []geminiMessage
	if strings.HasSuffix(session.Path, ".json") {
		var doc struct {
			Messages []geminiMessage `json:"messages"`
		}
		_ = json.Unmarshal(data, &doc)
		messages = doc.Messages
	} else {
		index := map[string]int{}
		for len(data) > 0 {
			line, rest, _ := bytes.Cut(data, []byte("\n"))
			data = rest
			var m geminiMessage
			if json.Unmarshal(line, &m) != nil || m.Type == "" {
				continue
			}
			if i, ok := index[m.ID]; ok && m.ID != "" {
				messages[i] = m
				continue
			}
			if m.ID != "" {
				index[m.ID] = len(messages)
			}
			messages = append(messages, m)
		}
	}
	var events []event
	for _, m := range messages {
		at := parseStamp(m.Timestamp)
		switch m.Type {
		case "user":
			events = append(events, contentEvents("user", m.Content, at)...)
		case "gemini":
			if !textOnly {
				var parts []string
				for _, th := range m.Thoughts {
					if text := strings.TrimSpace(strings.TrimSpace(th.Subject + ": " + th.Description)); text != ":" {
						parts = append(parts, text)
					}
				}
				if len(parts) > 0 {
					events = append(events, event{kind: "thinking", text: strings.Join(parts, "\n"), at: at})
				}
				for _, call := range m.ToolCalls {
					events = append(events, event{kind: "tool", name: call.Name, text: rawString(call.Args), at: at})
					result := rawString(call.ResultDisplay)
					if result == "" || result == "null" {
						result = rawString(call.Result)
					}
					if result != "" && result != "null" {
						events = append(events, event{kind: "tool", name: "result", text: result, at: at})
					}
				}
			}
			if text := strings.TrimSpace(rawString(m.Content)); text != "" && !isJSONNull(m.Content) {
				events = append(events, event{kind: "assistant", text: text, at: at})
			}
		}
	}
	return events
}
