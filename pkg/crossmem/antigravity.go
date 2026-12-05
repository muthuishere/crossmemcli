package crossmem

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The Antigravity CLI (Google) keeps its conversations under
// ~/.gemini/antigravity-cli:
//
//	conversation_summaries.db   one row per conversation in
//	                            conversation_summaries (title, workspace_uris,
//	                            last_modified_time, parent_conversation_id) and
//	                            the plain text of every step in the search
//	                            index's content table, conversations_fts_content
//	conversations/<id>.db       the steps themselves, as protobuf blobs
//
// The step payloads are an undocumented protobuf, so the text is read from the
// search index instead: per chunk, c13 is every user step's text concatenated
// and c14 every agent step's, with c8/c9 listing [step, byte offset] pairs that
// cut them back into steps. That gives the questions and answers, not tool
// calls. Each step's time is field 1 of its metadata blob, a
// google.protobuf.Timestamp, read from conversations/<id>.db when present.
// agent_name and project ids are never exported. Conversations with no indexed
// text have nothing to export and are not listed.
var antigravitySource = sessionSource{
	provider: "antigravity",
	list:     (*Client).listAntigravity,
	load:     (*Client).loadAntigravitySession,
	events:   (*Client).antigravityEvents,
}

func (c *Client) antigravityDB() string {
	return c.storePath("antigravity", "sqlite-summaries")
}

func openReadOnly(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(250)")
}

const antigravitySelect = `select s.conversation_id, s.title, s.workspace_uris, s.last_modified_time, s.parent_conversation_id
	from conversation_summaries s
	where s.conversation_id in (select c0 from conversations_fts_content where c1 >= 0)`

func (c *Client) listAntigravity(limit int, folders []string, includeSubagents bool) ([]Session, error) {
	dbPath := c.antigravityDB()
	if dbPath == "" {
		return nil, nil
	}
	db, err := openReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	base := antigravitySelect
	if !includeSubagents {
		base += ` and s.parent_conversation_id = ''`
	}
	query, args := listQuery(base+` order by s.last_modified_time desc`, limit, len(folders) > 0)
	rows, err := withRetry(c.log, "query antigravity sessions", func() (*sql.Rows, error) {
		return db.QueryContext(c.context(), query, args...)
	})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sessions []Session
	for rows.Next() {
		s, ok := c.scanAntigravity(rows, dbPath)
		if !ok {
			continue
		}
		if len(folders) > 0 && !matchesAnyFolder(s.Workspace, folders) {
			continue
		}
		sessions = append(sessions, s)
		if len(sessions) >= limit {
			break
		}
	}
	if err := c.canceled(); err != nil {
		return nil, err
	}
	return sessions, rows.Err()
}

func (c *Client) scanAntigravity(rows interface{ Scan(...any) error }, dbPath string) (Session, bool) {
	var id, title, uris, modified, parent string
	if rows.Scan(&id, &title, &uris, &modified, &parent) != nil {
		return Session{}, false
	}
	s := Session{
		Provider:  "antigravity",
		ID:        id,
		Ref:       "antigravity:" + id,
		Path:      dbPath,
		Bytes:     fileSize(antigravityConversationDB(dbPath, id)),
		Modified:  parseSQLiteTime(modified),
		Workspace: firstFileURIPath(uris),
		Title:     strings.TrimSpace(title),
	}
	if parent != "" {
		s.Parent = "antigravity:" + parent
	}
	return s, true
}

func (c *Client) loadAntigravitySession(id string) (Session, error) {
	dbPath := c.antigravityDB()
	if dbPath == "" || !safeRefID(id) {
		return Session{}, fmt.Errorf("antigravity session %q not found", id)
	}
	db, err := openReadOnly(dbPath)
	if err != nil {
		return Session{}, err
	}
	defer db.Close()
	row := db.QueryRow(antigravitySelect+` and s.conversation_id = ?`, id)
	if s, ok := c.scanAntigravity(row, dbPath); ok {
		return s, nil
	}
	return Session{}, fmt.Errorf("antigravity session %q not found", id)
}

// antigravityConversationDB is the per-conversation step store that sits
// beside the summaries database.
func antigravityConversationDB(summariesDB string, id string) string {
	return filepath.Join(filepath.Dir(summariesDB), "conversations", id+".db")
}

type antigravityStep struct {
	step int
	user bool
	text string
}

func (c *Client) antigravityEvents(session Session, _ bool) []event {
	if session.Path == "" || session.ID == "" {
		return nil
	}
	db, err := openReadOnly(session.Path)
	if err != nil {
		return nil
	}
	defer db.Close()
	rows, err := withRetry(c.log, "query antigravity steps", func() (*sql.Rows, error) {
		return db.Query(`select c8, c9, c13, c14 from conversations_fts_content where c0 = ? and c1 >= 0 order by c1`, session.ID)
	})
	if err != nil {
		c.log.debugf("antigravity events session=%q err=%q", session.ID, err)
		return nil
	}
	defer rows.Close()
	var steps []antigravityStep
	for rows.Next() {
		var userOffsets, agentOffsets, userBody, agentBody sql.NullString
		if rows.Scan(&userOffsets, &agentOffsets, &userBody, &agentBody) != nil {
			continue
		}
		steps = append(steps, splitSteps(userOffsets.String, userBody.String, true)...)
		steps = append(steps, splitSteps(agentOffsets.String, agentBody.String, false)...)
	}
	sort.SliceStable(steps, func(i, j int) bool { return steps[i].step < steps[j].step })
	times := c.antigravityStepTimes(antigravityConversationDB(session.Path, session.ID))
	var events []event
	for _, st := range steps {
		kind := "assistant"
		if st.user {
			kind = "user"
			if isSyntheticText(st.text) {
				continue
			}
		}
		events = append(events, event{kind: kind, text: st.text, at: times[st.step]})
	}
	return events
}

// splitSteps cuts one concatenated body back into its steps using the
// [[step, byteOffset], …] list stored next to it.
func splitSteps(offsets string, body string, user bool) []antigravityStep {
	var pairs [][2]int
	if offsets == "" || json.Unmarshal([]byte(offsets), &pairs) != nil {
		return nil
	}
	var steps []antigravityStep
	for i, p := range pairs {
		start := p[1]
		end := len(body)
		if i+1 < len(pairs) {
			end = pairs[i+1][1]
		}
		if start < 0 || start > len(body) || end < start {
			continue
		}
		if end > len(body) {
			end = len(body)
		}
		if text := strings.TrimSpace(body[start:end]); text != "" {
			steps = append(steps, antigravityStep{step: p[0], user: user, text: text})
		}
	}
	return steps
}

// antigravityStepTimes maps step index to creation time from the steps table
// of a conversation database. A missing or unreadable database yields no
// times, and the export falls back to the session's own.
func (c *Client) antigravityStepTimes(path string) map[int]time.Time {
	times := map[int]time.Time{}
	if _, err := os.Stat(path); err != nil {
		return times
	}
	db, err := openReadOnly(path)
	if err != nil {
		return times
	}
	defer db.Close()
	rows, err := db.Query(`select idx, substr(metadata, 1, 64) from steps`)
	if err != nil {
		c.log.debugf("antigravity step times path=%q err=%q", path, err)
		return times
	}
	defer rows.Close()
	for rows.Next() {
		var idx int
		var meta []byte
		if rows.Scan(&idx, &meta) != nil {
			continue
		}
		if t := protoTimestampField1(meta); !t.IsZero() {
			times[idx] = t
		}
	}
	return times
}

// protoTimestampField1 decodes field 1 of a protobuf message when it is a
// google.protobuf.Timestamp {1: seconds, 2: nanos}. Anything else — another
// wire type, a truncated blob, seconds outside 2001..2096 — returns zero.
func protoTimestampField1(b []byte) time.Time {
	if len(b) < 2 || b[0] != 0x0A {
		return time.Time{}
	}
	n, k := binary.Uvarint(b[1:])
	if k <= 0 || 1+k+int(n) > len(b) {
		return time.Time{}
	}
	msg := b[1+k : 1+k+int(n)]
	var secs, nanos uint64
	for i := 0; i < len(msg); {
		tag, k := binary.Uvarint(msg[i:])
		if k <= 0 || tag&7 != 0 {
			return time.Time{}
		}
		i += k
		v, k := binary.Uvarint(msg[i:])
		if k <= 0 {
			return time.Time{}
		}
		i += k
		switch tag >> 3 {
		case 1:
			secs = v
		case 2:
			nanos = v
		}
	}
	if secs < 1_000_000_000 || secs > 4_000_000_000 || nanos >= 1_000_000_000 {
		return time.Time{}
	}
	return time.Unix(int64(secs), int64(nanos)).UTC()
}

// parseSQLiteTime reads the "2006-01-02 15:04:05.999999+00:00" form Go's
// SQLite drivers write for datetime columns, and RFC 3339.
func parseSQLiteTime(value string) time.Time {
	for _, layout := range []string{"2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05-07:00", time.RFC3339Nano} {
		if t, err := time.Parse(layout, value); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// firstFileURIPath turns the first file:// URI of a JSON list into a path.
func firstFileURIPath(uris string) string {
	var list []string
	if json.Unmarshal([]byte(uris), &list) != nil {
		return ""
	}
	for _, uri := range list {
		if !strings.HasPrefix(uri, "file://") {
			continue
		}
		path := strings.TrimPrefix(uri, "file://")
		if decoded, err := url.PathUnescape(path); err == nil {
			path = decoded
		}
		if windowsFileURIPath.MatchString(path) {
			path = strings.TrimPrefix(path, "/")
		}
		return path
	}
	return ""
}
