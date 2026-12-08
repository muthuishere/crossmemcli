package crossmem

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Antigravity CLI (`agy`) keeps its data under ~/.gemini/antigravity-cli:
//
//   - conversation_summaries.db — one row per conversation (title, preview,
//     workspace_uris, last_modified_time, parent_conversation_id for subagents);
//   - conversations/<id>.db — one SQLite file per conversation whose `steps`
//     table holds protobuf payloads.
//
// A step of type 14 is a user turn (text at field 19.2) and type 15 an agent
// turn (the visible reply at field 20.1; absent while the agent is only
// calling tools). Tool calls, thinking and tool output are not carried over.
// The sibling history.jsonl, settings.json, brain/ and daemon/ are never read.
const (
	agyStepUser  = 14
	agyStepAgent = 15
)

func (c *Client) agySummaryDB() string {
	return c.storePath("agy", "sqlite-sessions")
}

func openAgySQLite(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(250)")
}

// agyConversationDB is the per-conversation database next to the summaries DB.
// The id must be a single path segment: it arrives from a user-supplied ref.
func (c *Client) agyConversationDB(id string) string {
	summary := c.agySummaryDB()
	if summary == "" || id == "" || id != filepath.Base(id) || strings.ContainsAny(id, "\\/") || id == "." || id == ".." {
		return ""
	}
	return filepath.Join(filepath.Dir(summary), "conversations", id+".db")
}

func (c *Client) listAgy(limit int, folders []string, includeSubagents bool) ([]Session, error) {
	dbPath := c.agySummaryDB()
	if dbPath == "" {
		return nil, nil
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return nil, nil
	}
	db, err := openAgySQLite(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	rows, err := withRetry(c.log, "query agy sessions", func() (*sql.Rows, error) {
		query, args := listQuery(`select conversation_id, title, last_modified_time, workspace_uris, parent_conversation_id
			from conversation_summaries where step_count > 0 order by last_modified_time desc`, limit, len(folders) > 0)
		return db.QueryContext(c.context(), query, args...)
	})
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sessions []Session
	for rows.Next() {
		var id string
		var title, updated, uris, parent sql.NullString
		if err := rows.Scan(&id, &title, &updated, &uris, &parent); err != nil {
			continue
		}
		if parent.String != "" && !includeSubagents {
			continue
		}
		session := agySession(id, dbPath, info.Size(), title.String, updated.String, uris.String, parent.String)
		if len(folders) > 0 && !matchesAnyFolder(session.Workspace, folders) {
			continue
		}
		sessions = append(sessions, session)
		if len(sessions) >= limit {
			break
		}
	}
	if err := c.canceled(); err != nil {
		return nil, err
	}
	return sessions, rows.Err()
}

func agySession(id, dbPath string, size int64, title, updated, uris, parent string) Session {
	s := Session{
		Provider:  "agy",
		ID:        id,
		Ref:       "agy:" + id,
		Path:      dbPath,
		Bytes:     size,
		Modified:  parseAgyTime(updated),
		Workspace: agyWorkspace(uris),
		Title:     title,
	}
	if parent != "" {
		s.Parent = "agy:" + parent
	}
	return s
}

func (c *Client) loadAgySession(id string) (Session, error) {
	dbPath := c.agySummaryDB()
	if dbPath == "" {
		return Session{}, os.ErrNotExist
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return Session{}, err
	}
	db, err := openAgySQLite(dbPath)
	if err != nil {
		return Session{}, err
	}
	defer db.Close()
	var title, updated, uris, parent sql.NullString
	row := db.QueryRow(`select title, last_modified_time, workspace_uris, parent_conversation_id from conversation_summaries where conversation_id = ?`, id)
	if err := row.Scan(&title, &updated, &uris, &parent); err != nil {
		return Session{}, fmt.Errorf("agy session %q: %w", id, err)
	}
	return agySession(id, dbPath, info.Size(), title.String, updated.String, uris.String, parent.String), nil
}

// agyWorkspace turns the first of the JSON array of file:// URIs into a path.
func agyWorkspace(uris string) string {
	var list []string
	if err := json.Unmarshal([]byte(uris), &list); err != nil || len(list) == 0 {
		return ""
	}
	p := strings.TrimPrefix(list[0], "file://")
	if decoded, err := url.PathUnescape(p); err == nil {
		p = decoded
	}
	if windowsFileURIPath.MatchString(p) {
		p = strings.TrimPrefix(p, "/")
	}
	return filepath.FromSlash(p)
}

func parseAgyTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	for _, layout := range []string{"2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05.999999999Z07:00", time.RFC3339Nano} {
		if t, err := time.Parse(layout, value); err == nil {
			return t.UTC()
		}
	}
	return parseTimeFlexible(value)
}

// agyEvents reads the user and agent turns of one conversation, in order.
func (c *Client) agyEvents(id string) []event {
	path := c.agyConversationDB(id)
	if path == "" {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	db, err := openAgySQLite(path)
	if err != nil {
		c.log.debugf("agy events open err=%q", err)
		return nil
	}
	defer db.Close()
	rows, err := withRetry(c.log, "query agy events", func() (*sql.Rows, error) {
		return db.Query(`select step_type, step_payload from steps where step_type in (?, ?) order by idx`, agyStepUser, agyStepAgent)
	})
	if err != nil {
		c.log.debugf("agy events query session=%q err=%q", id, err)
		return nil
	}
	defer rows.Close()

	var events []event
	for rows.Next() {
		var kind int
		var payload []byte
		if err := rows.Scan(&kind, &payload); err != nil {
			continue
		}
		at := time.Unix(pbSeconds(payload), 0).UTC()
		if at.Unix() <= 0 {
			at = time.Time{}
		}
		switch kind {
		case agyStepUser:
			text := strings.TrimSpace(pbString(pbField(payload, 19), 2))
			if text != "" && !isSyntheticText(text) {
				events = append(events, event{kind: "user", text: text, at: at})
			}
		case agyStepAgent:
			if text := strings.TrimSpace(pbString(pbField(payload, 20), 1)); text != "" {
				events = append(events, event{kind: "assistant", text: text, at: at})
			}
		}
	}
	return events
}

func (c *Client) agyQuestions(id string) (string, string) {
	first, last := "", ""
	for _, e := range c.agyEvents(id) {
		if e.kind != "user" {
			continue
		}
		if first == "" {
			first = e.text
		}
		last = e.text
	}
	return first, last
}

func (c *Client) agyPreview(id string, maxChars int) string {
	var chunks []string
	for _, e := range c.agyEvents(id) {
		if text := roleText(e.kind, e.text); text != "" {
			chunks = append(chunks, text)
		}
	}
	return fitPreview(chunks, "\n", maxChars)
}

// pbSeconds reads the step timestamp: payload field 5 -> field 1 -> field 1
// (a google.protobuf.Timestamp's seconds).
func pbSeconds(payload []byte) int64 {
	ts := pbField(pbField(payload, 5), 1)
	var secs int64
	pbEach(ts, func(num int, wire int, v uint64, _ []byte) bool {
		if num == 1 && wire == 0 {
			secs = int64(v)
			return false
		}
		return true
	})
	return secs
}

// pbField returns the first length-delimited field num of a protobuf message.
func pbField(msg []byte, num int) []byte {
	var out []byte
	pbEach(msg, func(n int, wire int, _ uint64, b []byte) bool {
		if n == num && wire == 2 {
			out = b
			return false
		}
		return true
	})
	return out
}

func pbString(msg []byte, num int) string { return string(pbField(msg, num)) }

// pbEach walks the top-level fields of a protobuf message, stopping when fn
// returns false or the bytes stop parsing. Only varint, fixed and
// length-delimited wire types occur in these stores; anything else ends the
// walk. It is deliberately tiny so the library takes on no protobuf dependency.
func pbEach(msg []byte, fn func(num int, wire int, v uint64, b []byte) bool) {
	i := 0
	varint := func() (uint64, bool) {
		var v uint64
		for shift := uint(0); i < len(msg) && shift < 70; shift += 7 {
			c := msg[i]
			i++
			v |= uint64(c&0x7f) << shift
			if c < 0x80 {
				return v, true
			}
		}
		return 0, false
	}
	for i < len(msg) {
		key, ok := varint()
		if !ok {
			return
		}
		num, wire := int(key>>3), int(key&7)
		switch wire {
		case 0:
			v, ok := varint()
			if !ok || !fn(num, wire, v, nil) {
				return
			}
		case 1, 5:
			size := 8
			if wire == 5 {
				size = 4
			}
			if i+size > len(msg) || !fn(num, wire, 0, nil) {
				return
			}
			i += size
		case 2:
			l, ok := varint()
			if !ok || l > uint64(len(msg)-i) {
				return
			}
			b := msg[i : i+int(l)]
			i += int(l)
			if !fn(num, wire, 0, b) {
				return
			}
		default:
			return
		}
	}
}
