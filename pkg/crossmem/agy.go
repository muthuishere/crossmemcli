package crossmem

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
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

	// A conversation can count no steps and still have its text in the CLI's
	// search index, which eachAgyEvent reads. Older releases have no index.
	with := "step_count > 0"
	if c.hasColumn(db, "conversations_fts_content", "c0") {
		with += " or conversation_id in (select c0 from conversations_fts_content where c1 >= 0)"
	}
	rows, err := withRetry(c.log, "query agy sessions", func() (*sql.Rows, error) {
		query, args := listQuery(`select conversation_id, title, last_modified_time, workspace_uris, parent_conversation_id
			from conversation_summaries where `+with+` order by last_modified_time desc`, limit, len(folders) > 0)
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
	var events []event
	c.eachAgyEvent(id, &readStats{}, func(e event) { events = append(events, e) })
	return events
}

// eachAgyEvent streams one conversation's turns. The step payloads hold the
// full text. A conversation with none of it there is read from the text the CLI
// indexed for its own search, in the summaries database.
func (c *Client) eachAgyEvent(id string, st *readStats, emit func(event)) {
	found := false
	c.eachAgyStep(id, st, func(e event) {
		found = true
		emit(e)
	})
	if !found {
		c.eachAgyIndexed(id, st, emit)
	}
}

func (c *Client) eachAgyStep(id string, st *readStats, emit func(event)) {
	path := c.agyConversationDB(id)
	if path == "" {
		return
	}
	if _, err := os.Stat(path); err != nil {
		return
	}
	db, err := openAgySQLite(path)
	if err != nil {
		c.log.debugf("agy events open err=%q", err)
		st.unreadable.Add(1)
		return
	}
	defer db.Close()
	rows, err := withRetry(c.log, "query agy events", func() (*sql.Rows, error) {
		return db.Query(`select step_type, step_payload from steps where step_type in (?, ?) order by idx`, agyStepUser, agyStepAgent)
	})
	if err != nil {
		c.log.debugf("agy events query session=%q err=%q", id, err)
		st.unreadable.Add(1)
		return
	}
	defer rows.Close()
	defer c.checkRows(rows, st)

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
				emit(event{kind: "user", text: text, at: at})
			}
		case agyStepAgent:
			if text := strings.TrimSpace(pbString(pbField(payload, 20), 1)); text != "" {
				emit(event{kind: "assistant", text: text, at: at})
			}
		}
	}
}

type agyIndexed struct {
	step int
	user bool
	text string
}

// eachAgyIndexed reads the search index: the user and agent bodies of a run of
// steps, each cut by its [[step, byteOffset], …] list.
func (c *Client) eachAgyIndexed(id string, st *readStats, emit func(event)) {
	path := c.agySummaryDB()
	if path == "" {
		return
	}
	db, err := openAgySQLite(path)
	if err != nil {
		st.unreadable.Add(1)
		return
	}
	defer db.Close()
	rows, err := db.Query(`select c8, c9, c13, c14 from conversations_fts_content where c0 = ? and c1 >= 0 order by c1`, id)
	if err != nil {
		// Older releases have no index.
		c.log.debugf("agy index query session=%q err=%q", id, err)
		if !strings.Contains(err.Error(), "no such") {
			st.unreadable.Add(1)
		}
		return
	}
	defer rows.Close()
	defer c.checkRows(rows, st)
	var steps []agyIndexed
	for rows.Next() {
		var userOffsets, agentOffsets, userBody, agentBody sql.NullString
		if rows.Scan(&userOffsets, &agentOffsets, &userBody, &agentBody) != nil {
			continue
		}
		steps = append(steps, splitSteps(userOffsets.String, userBody.String, true)...)
		steps = append(steps, splitSteps(agentOffsets.String, agentBody.String, false)...)
	}
	if len(steps) == 0 {
		return
	}
	sort.SliceStable(steps, func(i, j int) bool { return steps[i].step < steps[j].step })
	times := c.agyStepTimes(id)
	for _, s := range steps {
		kind := "assistant"
		if s.user {
			kind = "user"
			if isSyntheticText(s.text) {
				continue
			}
		}
		emit(event{kind: kind, text: s.text, at: times[s.step]})
	}
}

func splitSteps(offsets string, body string, user bool) []agyIndexed {
	var pairs [][2]int
	if offsets == "" || json.Unmarshal([]byte(offsets), &pairs) != nil {
		return nil
	}
	var steps []agyIndexed
	for i, p := range pairs {
		start, end := p[1], len(body)
		if i+1 < len(pairs) {
			end = min(pairs[i+1][1], len(body))
		}
		if start < 0 || start > len(body) || end < start {
			continue
		}
		if text := strings.TrimSpace(body[start:end]); text != "" {
			steps = append(steps, agyIndexed{step: p[0], user: user, text: text})
		}
	}
	return steps
}

// agyStepTimes maps step index to creation time, from field 1 of each step's
// metadata. A missing database yields none.
func (c *Client) agyStepTimes(id string) map[int]time.Time {
	times := map[int]time.Time{}
	path := c.agyConversationDB(id)
	if path == "" {
		return times
	}
	if _, err := os.Stat(path); err != nil {
		return times
	}
	db, err := openAgySQLite(path)
	if err != nil {
		return times
	}
	defer db.Close()
	rows, err := db.Query(`select idx, substr(metadata, 1, 64) from steps`)
	if err != nil {
		c.log.debugf("agy step times err=%q", err)
		return times
	}
	defer rows.Close()
	for rows.Next() {
		var idx int
		var meta []byte
		if rows.Scan(&idx, &meta) != nil {
			continue
		}
		pbEach(pbField(meta, 1), func(num int, wire int, v uint64, _ []byte) bool {
			if num == 1 && wire == 0 && v >= 1_000_000_000 && v <= 4_000_000_000 {
				times[idx] = time.Unix(int64(v), 0).UTC()
				return false
			}
			return true
		})
	}
	return times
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
