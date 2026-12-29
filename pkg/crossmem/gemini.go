package crossmem

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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
		files = append(files, globSessions(root, "*/chats/session-*.jsonl")...)
		files = append(files, globSessions(root, "*/chats/session-*.json")...)
	}
	return files
}

func (c *Client) listGemini(limit int, folders []string) ([]Session, error) {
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
	var h geminiHeader
	if strings.HasSuffix(path, ".jsonl") {
		head, _, _ := bytes.Cut(readHead(path, 64*1024), []byte("\n"))
		_ = json.Unmarshal(head, &h)
	} else {
		h, _ = readGeminiDocument(path, nil)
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

// readGeminiDocument walks an older whole-document chat one message at a time,
// so only the largest message is ever held. each may be nil.
func readGeminiDocument(path string, each func(geminiMessage)) (geminiHeader, error) {
	var h geminiHeader
	file, err := os.Open(path)
	if err != nil {
		return h, err
	}
	defer file.Close()
	dec := json.NewDecoder(bufio.NewReaderSize(file, 64<<10))
	if _, err := dec.Token(); err != nil {
		return h, err
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return h, err
		}
		var target any = &json.RawMessage{}
		switch key {
		case "sessionId":
			target = &h.SessionID
		case "startTime":
			target = &h.StartTime
		case "lastUpdated":
			target = &h.LastUpdated
		case "summary":
			target = &h.Summary
		case "messages":
			if _, err := dec.Token(); err != nil {
				return h, err
			}
			for dec.More() {
				var raw json.RawMessage
				if err := dec.Decode(&raw); err != nil {
					return h, err
				}
				var m geminiMessage
				if each != nil && json.Unmarshal(raw, &m) == nil {
					each(m)
				}
			}
			if _, err := dec.Token(); err != nil {
				return h, err
			}
			continue
		}
		if err := dec.Decode(target); err != nil {
			return h, err
		}
	}
	return h, nil
}

type geminiRecord struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

func (c *Client) geminiEvents(session Session, textOnly bool, maxLine int, st *readStats, emit func(event)) {
	message := func(m geminiMessage) { geminiMessageEvents(m, textOnly, emit) }
	if strings.HasSuffix(session.Path, ".json") {
		if _, err := readGeminiDocument(session.Path, message); err != nil {
			c.log.debugf("gemini events path=%q err=%q", session.Path, err)
			st.unreadable.Add(1)
		}
		return
	}
	// A message is re-appended under its id as it updates and the last copy
	// wins, in order of first appearance. The first pass finds the last copies,
	// so the second holds only the messages still waiting for an earlier one.
	var order []string
	last := map[string]int{}
	n := 0
	key := func(line []byte) (string, bool) {
		var r geminiRecord
		if json.Unmarshal(line, &r) != nil || r.Type == "" {
			return "", false
		}
		n++
		if r.ID == "" {
			return "\x00" + strconv.Itoa(n), true
		}
		return r.ID, true
	}
	c.eachFileLine(session.Path, maxLine, &readStats{}, func(line []byte) {
		if id, ok := key(line); ok {
			if _, seen := last[id]; !seen {
				order = append(order, id)
			}
			last[id] = n
		}
	})
	n = 0
	next := 0
	waiting := map[string]geminiMessage{}
	c.eachFileLine(session.Path, maxLine, st, func(line []byte) {
		id, ok := key(line)
		if !ok || last[id] != n {
			return
		}
		var m geminiMessage
		if json.Unmarshal(line, &m) != nil {
			return
		}
		waiting[id] = m
		for next < len(order) {
			ready, ok := waiting[order[next]]
			if !ok {
				break
			}
			delete(waiting, order[next])
			next++
			message(ready)
		}
	})
	// A file that changed between the passes may leave some behind.
	for _, id := range order[next:] {
		if m, ok := waiting[id]; ok {
			message(m)
		}
	}
}

func geminiMessageEvents(m geminiMessage, textOnly bool, emit func(event)) {
	at := parseStamp(m.Timestamp)
	switch m.Type {
	case "user":
		for _, e := range contentEvents("user", m.Content, at) {
			emit(e)
		}
	case "gemini":
		if !textOnly {
			var parts []string
			for _, th := range m.Thoughts {
				if text := strings.TrimSpace(th.Subject + ": " + th.Description); text != ":" {
					parts = append(parts, text)
				}
			}
			if len(parts) > 0 {
				emit(event{kind: "thinking", text: strings.Join(parts, "\n"), at: at})
			}
			for _, call := range m.ToolCalls {
				emit(event{kind: "tool", name: call.Name, text: rawString(call.Args), at: at})
				result := rawString(call.ResultDisplay)
				if result == "" || result == "null" {
					result = rawString(call.Result)
				}
				if result != "" && result != "null" {
					emit(event{kind: "tool", name: "result", text: result, at: at})
				}
			}
		}
		if text := strings.TrimSpace(rawString(m.Content)); text != "" && !isJSONNull(m.Content) {
			emit(event{kind: "assistant", text: text, at: at})
		}
	}
}
