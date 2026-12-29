package crossmem

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/muthuishere/crossmemcli/internal/budget"
)

// event is one conversational turn. No provider, model, agent, or token fields.
type event struct {
	kind string // user, assistant, tool, thinking
	name string
	text string
	at   time.Time
}

// turnMode says how much of a turn is kept.
type turnMode int

const (
	// turnFull keeps every message: tool calls, output and thinking.
	turnFull turnMode = iota
	// turnLite keeps only the question and the answer.
	turnLite
	// turnSlim is turnLite for `export --slim`: tool traffic is skipped before
	// decoding where the store allows, and does not start a turn of its own.
	turnSlim
)

// eachQA calls emit with each question/answer turn of session as it is read, so
// a transcript is never held whole.
func (c *Client) eachQA(session Session, mode turnMode, plan budget.Plan, st *readStats, emit func(QARecord)) {
	turns := newTurnBuilder(session, mode, plan.MaxTurn, emit)
	c.eachEvent(session, mode == turnSlim, plan.MaxLine, st, turns.add)
	turns.flush()
	st.cutTurns.Add(int64(turns.cut))
	raise(&st.largest, turns.largest)
}

// sessionEvents returns every event of one session, for Transcript and previews.
func (c *Client) sessionEvents(session Session) []event {
	var events []event
	plan, st := c.plan(), &readStats{}
	c.eachEvent(session, false, plan.MaxLine, st, func(e event) { events = append(events, e) })
	c.report(st, plan.MaxLine, plan.MaxTurn)
	return events
}

// eachEvent streams one session's events in order. textOnly asks for user and
// assistant text: tool traffic may then be left unread.
func (c *Client) eachEvent(session Session, textOnly bool, maxLine int, st *readStats, emit func(event)) {
	if src, ok := sourceFor(session.Provider); ok {
		src.events(c, session, textOnly, maxLine, st, emit)
		return
	}
	switch session.Provider {
	case "devin":
		c.eachDevinEvent(session.ID, textOnly, st, emit)
	case "opencode":
		c.eachOpenCodeEvent(session.ID, textOnly, st, emit)
	case "agy":
		c.eachAgyEvent(session.ID, st, emit)
	case "copilot-cli":
		for _, e := range c.copilotCLIEvents(session.ID, st) {
			emit(e)
		}
	default:
		c.eachJSONLEvent(session.Path, session.Provider, textOnly, maxLine, st, emit)
	}
}

// A text-only read skips whole lines that can only hold tool traffic before
// decoding them: a Claude tool result is a "user" line carrying toolUseResult,
// and every Codex line with conversational text names a message type.
var (
	claudeToolResultKey = []byte(`"toolUseResult"`)
	codexMessageKey     = []byte(`message"`)
)

func (c *Client) eachJSONLEvent(path string, provider string, textOnly bool, maxLine int, st *readStats, emit func(event)) {
	c.eachFileLine(path, maxLine, st, func(line []byte) {
		if textOnly && (provider == "claude" && bytes.Contains(line, claudeToolResultKey) ||
			provider == "codex" && !bytes.Contains(line, codexMessageKey)) {
			return
		}
		for _, e := range eventsFromLine(line, provider) {
			emit(e)
		}
	})
}

func eventsFromLine(line []byte, provider string) []event {
	switch {
	case provider == "codex":
		return codexLineEvents(line)
	case provider == "claude":
		return claudeLineEvents(line)
	case provider == "karya":
		return karyaLineEvents(line)
	case isVSCodeChat(provider):
		var obj map[string]any
		if json.Unmarshal(line, &obj) != nil {
			return nil
		}
		return copilotEvents(obj)
	default:
		return nil
	}
}

type claudeLine struct {
	Type          string          `json:"type"`
	Timestamp     string          `json:"timestamp"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
	IsMeta        bool            `json:"isMeta"`
	Message       struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type claudeBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Thinking string          `json:"thinking"`
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
	Content  json.RawMessage `json:"content"`
}

func claudeLineEvents(line []byte) []event {
	var obj claudeLine
	if json.Unmarshal(line, &obj) != nil {
		return nil
	}
	if obj.IsMeta || (obj.Type != "user" && obj.Type != "assistant") {
		return nil
	}
	at := parseStamp(obj.Timestamp)
	events := contentEvents(obj.Type, obj.Message.Content, at)
	if obj.Type == "user" && len(obj.ToolUseResult) > 0 && !hasKind(events, "tool") {
		if text := rawString(obj.ToolUseResult); text != "" {
			events = append(events, event{kind: "tool", name: "result", text: text, at: at})
		}
	}
	return events
}

func contentEvents(role string, raw json.RawMessage, at time.Time) []event {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil
		}
		s = strings.TrimSpace(s)
		if s == "" || (role == "user" && isSyntheticText(s)) {
			return nil
		}
		return []event{{kind: role, text: s, at: at}}
	}
	var blocks []claudeBlock
	if json.Unmarshal(raw, &blocks) != nil {
		if s := strings.TrimSpace(string(raw)); s != "" {
			return []event{{kind: role, text: s, at: at}}
		}
		return nil
	}
	var events []event
	for _, block := range blocks {
		switch block.Type {
		case "text", "input_text", "output_text", "":
			text := strings.TrimSpace(block.Text)
			if text == "" {
				continue
			}
			if role == "user" && isSyntheticText(text) {
				continue
			}
			events = append(events, event{kind: role, text: text, at: at})
		case "thinking":
			if text := strings.TrimSpace(block.Thinking); text != "" {
				events = append(events, event{kind: "thinking", text: text, at: at})
			} else if text := strings.TrimSpace(block.Text); text != "" {
				events = append(events, event{kind: "thinking", text: text, at: at})
			}
		case "tool_use", "function_call", "custom_tool_use":
			text := rawString(block.Input)
			events = append(events, event{kind: "tool", name: block.Name, text: text, at: at})
		case "tool_result":
			text := rawString(block.Content)
			if text == "" {
				text = strings.TrimSpace(block.Text)
			}
			if text != "" {
				events = append(events, event{kind: "tool", name: "result", text: text, at: at})
			}
		}
	}
	return events
}

type codexLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Payload   struct {
		Type      string          `json:"type"`
		Role      string          `json:"role"`
		Name      string          `json:"name"`
		Message   string          `json:"message"`
		Content   json.RawMessage `json:"content"`
		Arguments json.RawMessage `json:"arguments"`
		Input     json.RawMessage `json:"input"`
		Output    json.RawMessage `json:"output"`
	} `json:"payload"`
}

func codexLineEvents(line []byte) []event {
	var obj codexLine
	if json.Unmarshal(line, &obj) != nil {
		return nil
	}
	at := parseStamp(obj.Timestamp)
	p := obj.Payload
	if obj.Type == "event_msg" && p.Type == "user_message" {
		text := strings.TrimSpace(p.Message)
		if text == "" || isSyntheticText(text) {
			return nil
		}
		return []event{{kind: "user", text: text, at: at}}
	}
	if obj.Type != "response_item" {
		return nil
	}
	switch p.Type {
	case "message":
		role := p.Role
		if role != "user" && role != "assistant" {
			return nil
		}
		return contentEvents(role, p.Content, at)
	case "function_call", "custom_tool_call", "tool_use", "custom_tool_call_input":
		text := rawString(p.Arguments)
		if text == "" {
			text = rawString(p.Input)
		}
		return []event{{kind: "tool", name: p.Name, text: text, at: at}}
	case "function_call_output", "custom_tool_call_output", "tool_result":
		text := rawString(p.Output)
		if text == "" {
			text = rawString(p.Content)
		}
		if text == "" {
			return nil
		}
		return []event{{kind: "tool", name: "result", text: text, at: at}}
	default:
		return nil
	}
}

func copilotEvents(obj map[string]any) []event {
	typ := stringValue(obj["type"])
	data := asMap(obj["data"])
	if typ == "user.message" {
		text := strings.TrimSpace(stringValue(data["content"]))
		if text == "" || isSyntheticText(text) {
			return nil
		}
		return []event{{kind: "user", text: text}}
	}
	if typ == "assistant.message" {
		text := strings.TrimSpace(stringValue(data["content"]))
		if text == "" {
			return nil
		}
		return []event{{kind: "assistant", text: text}}
	}

	var requests []any
	if kind, ok := obj["kind"].(float64); ok {
		switch kind {
		case 0:
			if v := asMap(obj["v"]); v != nil {
				requests, _ = v["requests"].([]any)
			}
		case 2:
			if keyPath, ok := obj["k"].([]any); ok && len(keyPath) >= 1 && stringValue(keyPath[0]) == "requests" {
				requests = asList(obj["v"])
			}
		}
	}
	var events []event
	for _, item := range requests {
		req := asMap(item)
		if req == nil {
			continue
		}
		if msg := asMap(req["message"]); msg != nil {
			text := strings.TrimSpace(stringValue(msg["text"]))
			if text != "" && !isSyntheticText(text) {
				events = append(events, event{kind: "user", text: text})
			}
		}
		if text := strings.TrimSpace(copilotResponseText(req)); text != "" {
			events = append(events, event{kind: "assistant", text: text})
		}
	}
	return events
}

// turnBuilder groups events into turns: a question and everything that followed
// until the next one.
type turnBuilder struct {
	session Session
	mode    turnMode
	// fallback is the time of a turn the store did not timestamp: the turn
	// before it, else the session's start. Both stay put as a session grows.
	fallback time.Time
	// maxBytes caps the text kept for one turn; cut counts turns that hit it.
	maxBytes int
	emit     func(QARecord)

	current  *QARecord
	answer   strings.Builder
	messaged bool // the turn has content, whether or not it is being kept
	size     int
	over     bool
	cut      int
	largest  int
}

func newTurnBuilder(session Session, mode turnMode, maxBytes int, emit func(QARecord)) *turnBuilder {
	fallback := session.created
	if fallback.IsZero() {
		fallback = session.Modified
	}
	return &turnBuilder{session: session, mode: mode, fallback: fallback.UTC(), maxBytes: maxBytes, emit: emit}
}

func (b *turnBuilder) flush() {
	if b.current == nil {
		return
	}
	if b.current.Q != "" || b.messaged {
		b.current.A = b.answer.String()
		b.emit(*b.current)
	}
	if b.over {
		b.cut++
	}
	b.largest = max(b.largest, b.size)
	b.current, b.messaged, b.size, b.over = nil, false, 0, false
	b.answer.Reset()
}

func (b *turnBuilder) start(q string, at time.Time) {
	b.flush()
	if at.IsZero() {
		at = b.fallback
	} else {
		b.fallback = at
	}
	b.current = &QARecord{
		SessionID: b.session.ID,
		Folder:    b.session.Workspace,
		Q:         q,
		Time:      at.UTC().Format(time.RFC3339),
	}
	if q != "" {
		b.size = len(q)
		b.message(Message{Role: "user", Content: q})
	}
}

func (b *turnBuilder) ensure(at time.Time) {
	if b.current == nil {
		b.start("", at)
	}
}

func (b *turnBuilder) message(m Message) {
	b.messaged = true
	if b.mode == turnFull {
		b.current.Messages = append(b.current.Messages, m)
	}
}

// room reports whether n more bytes of this turn may be kept.
func (b *turnBuilder) room(n int) bool {
	if b.maxBytes > 0 && b.size+n > b.maxBytes {
		b.over = true
		return false
	}
	b.size += n
	return true
}

func (b *turnBuilder) add(ev event) {
	switch ev.kind {
	case "user":
		if ev.text != "" {
			b.start(ev.text, ev.at)
		}
	case "assistant":
		if ev.text == "" {
			return
		}
		b.ensure(ev.at)
		b.messaged = true
		if !b.room(len(ev.text)) {
			return
		}
		if b.answer.Len() > 0 {
			b.answer.WriteString("\n\n")
		}
		b.answer.WriteString(ev.text)
		b.message(Message{Role: "assistant", Content: ev.text})
	case "thinking", "tool":
		if ev.text == "" && (ev.kind == "thinking" || ev.name == "") {
			return
		}
		if b.mode == turnSlim {
			return
		}
		b.ensure(ev.at)
		b.messaged = true
		// Lite turns do not keep these, so they cost no room.
		if b.mode != turnFull || !b.room(len(ev.text)) {
			return
		}
		m := Message{Role: ev.kind, Content: ev.text}
		if ev.kind == "tool" {
			m.Name = ev.name
		}
		b.message(m)
	}
}

func qaPairs(events []event, session Session) []QARecord {
	var pairs []QARecord
	b := newTurnBuilder(session, turnFull, 0, func(qa QARecord) { pairs = append(pairs, qa) })
	for _, ev := range events {
		b.add(ev)
	}
	b.flush()
	return pairs
}

func parseStamp(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, value); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func rawString(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	}
	if raw[0] == '[' {
		var blocks []claudeBlock
		if json.Unmarshal(raw, &blocks) == nil {
			var b strings.Builder
			for _, block := range blocks {
				text := strings.TrimSpace(block.Text)
				if text == "" {
					text = strings.TrimSpace(block.Thinking)
				}
				if text == "" {
					text = rawString(block.Content)
				}
				if text == "" {
					continue
				}
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(text)
			}
			if b.Len() > 0 {
				return b.String()
			}
		}
	}
	return string(raw)
}

func hasKind(events []event, kind string) bool {
	for _, ev := range events {
		if ev.kind == kind {
			return true
		}
	}
	return false
}

func asMap(value any) map[string]any {
	m, _ := value.(map[string]any)
	return m
}

func asList(value any) []any {
	if value == nil {
		return nil
	}
	if list, ok := value.([]any); ok {
		return list
	}
	return []any{value}
}

func (c *Client) eachDevinEvent(sessionID string, textOnly bool, st *readStats, emit func(event)) {
	if sessionID == "" {
		return
	}
	dbPath := c.devinDB()
	if dbPath == "" {
		return
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(250)")
	if err != nil {
		c.log.debugf("devin events open err=%q", err)
		return
	}
	defer db.Close()
	// created_at is each node's own time; older stores lack the column.
	createdAt := "0"
	if c.hasColumn(db, "message_nodes", "created_at") {
		createdAt = "coalesce(created_at, 0)"
	}
	query := `select chat_message, ` + createdAt + ` from message_nodes where session_id = ?`
	if textOnly {
		query += ` and case when json_valid(chat_message) then json_extract(chat_message, '$.role') end in ('user', 'assistant')`
	}
	rows, err := withRetry(c.log, "query devin events", func() (*sql.Rows, error) {
		return db.Query(query+` order by node_id`, sessionID)
	})
	if err != nil {
		c.log.debugf("devin events query session=%q err=%q", sessionID, err)
		st.unreadable.Add(1)
		return
	}
	defer rows.Close()
	defer c.checkRows(rows, st)
	for rows.Next() {
		var raw string
		var created int64
		if err := rows.Scan(&raw, &created); err != nil {
			continue
		}
		at := unixFlexible(created)
		var obj map[string]any
		if json.Unmarshal([]byte(raw), &obj) != nil {
			continue
		}
		role := stringValue(obj["role"])
		if role != "user" && role != "assistant" {
			if name := stringValue(obj["tool"]); name != "" {
				emit(event{kind: "tool", name: name, text: rawString(jsonRaw(obj["content"])), at: at})
			}
			continue
		}
		for _, e := range contentEvents(role, jsonRaw(obj["content"]), at) {
			emit(e)
		}
	}
}

func (c *Client) copilotCLIEvents(sessionID string, st *readStats) []event {
	if sessionID == "" {
		return nil
	}
	db, _, _, err := c.openCopilotCLIDB()
	if err != nil {
		c.log.debugf("copilot-cli events open err=%q", err)
		st.unreadable.Add(1)
		return nil
	}
	defer db.Close()
	stamp := "''"
	if c.hasColumn(db, "turns", "timestamp") {
		stamp = "coalesce(timestamp, '')"
	}
	rows, err := withRetry(c.log, "query copilot-cli events", func() (*sql.Rows, error) {
		return db.Query(`select user_message, assistant_response, `+stamp+` from turns where session_id = ? order by turn_index`, sessionID)
	})
	if err != nil {
		c.log.debugf("copilot-cli events query session=%q err=%q", sessionID, err)
		st.unreadable.Add(1)
		return nil
	}
	defer rows.Close()
	defer c.checkRows(rows, st)
	var events []event
	for rows.Next() {
		var user, assistant sql.NullString
		var when string
		if err := rows.Scan(&user, &assistant, &when); err != nil {
			continue
		}
		at := parseStamp(when)
		if text := strings.TrimSpace(user.String); text != "" && !isSyntheticText(text) {
			events = append(events, event{kind: "user", text: text, at: at})
		}
		if text := strings.TrimSpace(assistant.String); text != "" {
			events = append(events, event{kind: "assistant", text: text, at: at})
		}
	}
	return events
}

// checkRows counts a query that stopped part way.
func (c *Client) checkRows(rows *sql.Rows, st *readStats) {
	if err := rows.Err(); err != nil {
		c.log.debugf("query rows err=%q", err)
		st.unreadable.Add(1)
	}
}

func (c *Client) eachOpenCodeEvent(sessionID string, textOnly bool, st *readStats, emit func(event)) {
	if sessionID == "" {
		return
	}
	// The first database that has anything for this session is the one.
	for _, dbPath := range c.openCodeDBs() {
		found := false
		c.eachOpenCodeEventInDB(dbPath, sessionID, textOnly, st, func(e event) {
			found = true
			emit(e)
		})
		if found {
			return
		}
	}
}

func (c *Client) eachOpenCodeEventInDB(dbPath string, sessionID string, textOnly bool, st *readStats, emit func(event)) {
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(250)")
	if err != nil {
		c.log.debugf("opencode events open db=%q err=%q", dbPath, err)
		return
	}
	defer db.Close()
	query := `select ` + openCodeRole + `, p.data, m.time_created from part p join message m on m.id = p.message_id where p.session_id = ?`
	if textOnly {
		// Tool parts carry whole command outputs; do not pull them out.
		query += ` and case when json_valid(p.data) then json_extract(p.data, '$.type') end = 'text'`
	}
	rows, err := withRetry(c.log, "query opencode events", func() (*sql.Rows, error) {
		return db.Query(query+` order by m.time_created, p.time_created`, sessionID)
	})
	if err != nil {
		c.log.debugf("opencode events query session=%q err=%q", sessionID, err)
		st.unreadable.Add(1)
		return
	}
	defer rows.Close()
	defer c.checkRows(rows, st)
	for rows.Next() {
		var messageData, partData string
		var created int64
		if err := rows.Scan(&messageData, &partData, &created); err != nil {
			continue
		}
		at := unixFlexible(created)
		var part map[string]any
		if json.Unmarshal([]byte(partData), &part) != nil {
			continue
		}
		role := "assistant"
		var msg map[string]any
		if json.Unmarshal([]byte(messageData), &msg) == nil {
			if r := stringValue(msg["role"]); r != "" {
				role = r
			}
		}
		switch stringValue(part["type"]) {
		case "text":
			text := strings.TrimSpace(stringValue(part["text"]))
			if text == "" || (role == "user" && isSyntheticText(text)) {
				continue
			}
			if role != "user" && role != "assistant" {
				role = "assistant"
			}
			emit(event{kind: role, text: text, at: at})
		case "tool":
			name := stringValue(part["tool"])
			if name == "" {
				name = stringValue(part["name"])
			}
			state := asMap(part["state"])
			input := part["input"]
			if input == nil && state != nil {
				input = state["input"]
			}
			output := part["output"]
			if output == nil && state != nil {
				output = state["output"]
			}
			if text := rawString(jsonRaw(input)); text != "" || name != "" {
				emit(event{kind: "tool", name: name, text: text, at: at})
			}
			if text := rawString(jsonRaw(output)); text != "" {
				emit(event{kind: "tool", name: "result", text: text, at: at})
			}
		case "reasoning", "thinking":
			if text := strings.TrimSpace(stringValue(part["text"])); text != "" {
				emit(event{kind: "thinking", text: text, at: at})
			}
		}
	}
}

func jsonRaw(value any) json.RawMessage {
	switch v := value.(type) {
	case json.RawMessage:
		return v
	case string:
		b, _ := json.Marshal(v)
		return b
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		return b
	}
}
