package crossmem

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func jsonLines(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

// readQA reads an exported qa.jsonl back, keeping each line's raw keys so a
// test can assert a field is absent rather than merely empty.
func readQA(t *testing.T, path string) ([]QARecord, []map[string]any) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var recs []QARecord
	var raws []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 8<<20)
	for sc.Scan() {
		var rec QARecord
		var raw map[string]any
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(sc.Bytes(), &raw)
		recs = append(recs, rec)
		raws = append(raws, raw)
	}
	return recs, raws
}

// exportFor runs a conversation export of one folder and reads it back.
func exportFor(t *testing.T, c *Client, opts ConvExportOptions) ([]QARecord, []map[string]any, string) {
	t.Helper()
	if opts.Out == "" {
		opts.Out = t.TempDir()
	}
	res, err := c.exportConversations(opts)
	if err != nil {
		t.Fatal(err)
	}
	recs, raws := readQA(t, res.QAFile)
	b, _ := os.ReadFile(res.QAFile)
	return recs, raws, string(b)
}

// jsonText is s as it appears inside a JSON string: Windows paths have
// backslashes.
func jsonText(s string) string {
	b, _ := json.Marshal(s)
	return string(b[1 : len(b)-1])
}

// assertNoLeak fails when any banned marker — a model or agent name, token
// counts, harness preambles — reaches the export.
func assertNoLeak(t *testing.T, output string, banned ...string) {
	t.Helper()
	for _, b := range banned {
		if strings.Contains(output, b) {
			t.Fatalf("export leaked %q:\n%s", b, output)
		}
	}
}

func writeGrokSession(t *testing.T, root string, cwd string, id string) {
	t.Helper()
	// Grok names this folder after the workspace; summary.json is what is read.
	dir := filepath.Join(root, "%2Fwork%2F"+filepath.Base(filepath.Dir(cwd)), id)
	mustWrite(t, filepath.Join(dir, "summary.json"), `{"info":{"id":"`+id+`","cwd":"`+jsonText(cwd)+`"},"generated_title":"Fix the exporter","created_at":"2026-11-01T10:00:00Z","updated_at":"2026-11-01T10:05:00Z","current_model_id":"grok-9-secret-model","agent_name":"grok-build-plan"}`)
	mustWrite(t, filepath.Join(dir, "rewind_points.jsonl"), jsonLines(
		`{"prompt_index":0,"created_at":"2026-11-01T10:00:01Z","file_snapshots":{}}`,
		`{"prompt_index":1,"created_at":"2026-11-01T10:03:00Z","file_snapshots":{}}`,
	))
	mustWrite(t, filepath.Join(dir, "chat_history.jsonl"), jsonLines(
		`{"type":"system","content":"You are Grok 9 released by xAI."}`,
		`{"type":"user","content":[{"type":"text","text":"<user_info>\nOS Version: macos\nWorkspace Path: /x\n</user_info>"}]}`,
		`{"type":"user","content":[{"type":"text","text":"<system-reminder>\nskills list\n</system-reminder>"}],"synthetic_reason":"system_reminder"}`,
		`{"type":"user","content":[{"type":"text","text":"<user_query>\nwhy does export drop rows?\n</user_query>"}],"prompt_index":0}`,
		`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"look at the writer"}],"encrypted_content":"QUJD","status":"completed"}`,
		`{"type":"assistant","content":"Checking the writer.","tool_calls":[{"id":"call-1","name":"read_file","arguments":"{\"target_file\":\"convexport.go\"}"}],"model_id":"grok-9-secret-model","model_fingerprint":"fp_x","reasoning_effort":"low"}`,
		`{"type":"tool_result","tool_call_id":"call-1","content":"package crossmem","images":[{"type":"image","url":"data:image/png;base64,iVBORw0KGgo="}]}`,
		`{"type":"assistant","content":"The flush drops answer-only records.","model_id":"grok-9-secret-model"}`,
		`{"type":"user","content":[{"type":"text","text":"<user_query>\nfix it\n</user_query>"}],"prompt_index":1}`,
		`{"type":"assistant","content":"Fixed.","model_id":"grok-9-secret-model"}`,
	))
}

func TestGrokListLoadExport(t *testing.T) {
	work := filepath.Join(t.TempDir(), "repo")
	root := filepath.Join(t.TempDir(), "grok", "sessions")
	writeGrokSession(t, root, work, "01a2-grok-1")
	writeGrokSession(t, root, filepath.Join(t.TempDir(), "elsewhere"), "01a2-grok-2")
	c := newTestClient(t, map[string]string{"grok:sessions": root})

	sessions, err := c.listSessions(ListOptions{Provider: "grok", CWD: work, Limit: 10, Questions: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("want 1 grok session in %s, got %#v", work, sessions)
	}
	s := sessions[0]
	if s.Ref != "grok:01a2-grok-1" || s.Workspace != work || s.Title != "Fix the exporter" {
		t.Fatalf("unexpected session %#v", s)
	}
	if s.FirstQuestion != "why does export drop rows?" || s.LastQuestion != "fix it" {
		t.Fatalf("questions = %q / %q", s.FirstQuestion, s.LastQuestion)
	}

	loaded, err := c.resolveRef(s.Ref)
	if err != nil || loaded.ID != s.ID || loaded.Path != s.Path {
		t.Fatalf("resolveRef(%q) = %#v, %v", s.Ref, loaded, err)
	}
	if _, err := c.resolveRef("grok:../../etc"); err == nil {
		t.Fatal("a ref that escapes the store must be rejected")
	}
	preview := c.computePreviews([]Session{loaded}, 4000)[0]
	if !strings.Contains(preview, "user: why does export drop rows?") || !strings.Contains(preview, "assistant: Fixed.") {
		t.Fatalf("preview missing turns:\n%s", preview)
	}

	recs, _, out := exportFor(t, c, ConvExportOptions{Provider: "grok", CWD: work})
	if len(recs) != 2 {
		t.Fatalf("want 2 Q&A records, got %d:\n%s", len(recs), out)
	}
	if recs[0].Q != "why does export drop rows?" || recs[0].A != "Checking the writer.\n\nThe flush drops answer-only records." {
		t.Fatalf("record 0 = %#v", recs[0])
	}
	if recs[0].Time != "2026-11-01T10:00:01Z" || recs[1].Time != "2026-11-01T10:03:00Z" {
		t.Fatalf("times come from rewind points: %q %q", recs[0].Time, recs[1].Time)
	}
	if recs[0].Folder != work || recs[0].SessionID != "01a2-grok-1" {
		t.Fatalf("record 0 folder/session = %q %q", recs[0].Folder, recs[0].SessionID)
	}
	roles := []string{}
	for _, m := range recs[0].Messages {
		roles = append(roles, m.Role+":"+m.Name)
	}
	if got := strings.Join(roles, ","); got != "user:,thinking:,assistant:,tool:read_file,tool:result,assistant:" {
		t.Fatalf("messages = %s", got)
	}
	assertNoLeak(t, out, "grok-9-secret-model", "grok-build-plan", "Grok 9", "user_info", "system-reminder", "base64", "QUJD", "fp_x", "reasoning_effort")
}

func writeKimiSession(t *testing.T, root string, ws string, id string, state string) {
	t.Helper()
	dir := filepath.Join(root, "wd_repo_abc123", id)
	mustWrite(t, filepath.Join(dir, "state.json"), state)
	mustWrite(t, filepath.Join(dir, "agents", "main", "wire.jsonl"), jsonLines(
		`{"type":"metadata","protocol_version":"1.5","created_at":1793000000000}`,
		`{"type":"profile.bind","agentId":"main","modelAlias":"kimi-code/k9-secret","systemPrompt":"You are Kimi Code CLI","time":1793000000001}`,
		`{"type":"turn.prompt","agentId":"main","input":[{"type":"text","text":"how do I list sessions?"}],"origin":{"kind":"user"},"time":1793000000002}`,
		`{"type":"context.append_message","agentId":"main","message":{"role":"user","content":[{"type":"text","text":"how do I list sessions?"}],"toolCalls":[],"origin":{"kind":"user"}},"time":1793000001000}`,
		`{"type":"context.append_message","agentId":"main","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>date changed</system-reminder>"}],"origin":{"kind":"injection","variant":"date_change"}},"time":1793000001001}`,
		`{"type":"context.append_message","agentId":"main","message":{"role":"user","content":[{"type":"text","text":"Skill tool loaded instructions"}],"origin":{"kind":"skill_activation"}},"time":1793000001002}`,
		`{"type":"agent.message.appended","message":{"message":{"role":"user","content":[{"type":"text","text":"how do I list sessions?"}]},"meta":{"origin":{"kind":"user"}}},"time":1793000001003}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"content.part","part":{"type":"think","think":"read list.go"}},"time":1793000002000}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"tool.call","name":"Bash","args":{"command":"ls"},"argsRaw":"{\"command\": \"ls\"}"},"time":1793000002001}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"tool.result","toolCallId":"t1","result":{"output":"list.go","durationMs":2}},"time":1793000002002}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"content.part","part":{"type":"text","text":"Run crossmem list."}},"time":1793000003000}`,
		`{"type":"usage.record","agentId":"main","model":"kimi-code/k9-secret","usage":{"inputOther":10,"output":5},"time":1793000003001}`,
	))
}

func TestKimiListLoadExport(t *testing.T) {
	work := filepath.Join(t.TempDir(), "repo")
	root := filepath.Join(t.TempDir(), "kimi", "sessions")
	writeKimiSession(t, root, work, "session_v1", `{"createdAt":"2026-10-01T00:00:00Z","updatedAt":"2026-10-01T00:00:00Z","title":"New Session","isCustomTitle":false,"workDir":"`+jsonText(work)+`"}`)
	writeKimiSession(t, root, work, "session_v2", `{"id":"session_v2","version":2,"cwd":"`+jsonText(work)+`","createdAt":1793000000000,"updatedAt":1793000003000,"isCustomTitle":false}`)
	c := newTestClient(t, map[string]string{"kimi:sessions": root})

	sessions, err := c.listSessions(ListOptions{Provider: "kimi", CWD: work, Limit: 10, Questions: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Fatalf("want both state.json versions listed, got %#v", sessions)
	}
	for _, s := range sessions {
		if s.Workspace != work || s.Title != "" || s.FirstQuestion != "how do I list sessions?" {
			t.Fatalf("unexpected session %#v", s)
		}
	}
	if _, err := c.resolveRef("kimi:session_v2"); err != nil {
		t.Fatal(err)
	}

	recs, _, out := exportFor(t, c, ConvExportOptions{Provider: "kimi", CWD: work})
	if len(recs) != 2 {
		t.Fatalf("want one Q&A per session (no duplicate from agent.message.appended), got %d:\n%s", len(recs), out)
	}
	r := recs[0]
	if r.Q != "how do I list sessions?" || r.A != "Run crossmem list." || r.Time != "2026-10-26T07:33:21Z" {
		t.Fatalf("record = %#v", r)
	}
	roles := []string{}
	for _, m := range r.Messages {
		roles = append(roles, m.Role+":"+m.Name)
	}
	if got := strings.Join(roles, ","); got != "user:,thinking:,tool:Bash,tool:result,assistant:" {
		t.Fatalf("messages = %s", got)
	}
	assertNoLeak(t, out, "k9-secret", "You are Kimi", "system-reminder", "Skill tool loaded", "inputOther")
}

func TestGeminiListLoadExport(t *testing.T) {
	work := filepath.Join(t.TempDir(), "repo")
	legacy := filepath.Join(t.TempDir(), "legacy")
	home := filepath.Join(t.TempDir(), ".gemini")
	root := filepath.Join(home, "tmp")
	mustWrite(t, filepath.Join(root, "repo", ".project_root"), work)
	mustWrite(t, filepath.Join(root, "repo", "chats", "session-2026-11-04T12-36-50bb0982.jsonl"), jsonLines(
		`{"sessionId":"50bb0982-13e5-428e-8af1-b2a61e8ddbbb","projectHash":"abc","startTime":"2026-11-04T12:36:34.110Z","lastUpdated":"2026-11-04T12:36:34.110Z","kind":"main"}`,
		`{"id":"u0","timestamp":"2026-11-04T12:36:34.110Z","type":"user","content":[{"text":"<session_context>\nThis is the Gemini CLI.\n</session_context>"}]}`,
		`{"$set":{"lastUpdated":"2026-11-04T12:36:35.000Z"}}`,
		`{"id":"u1","timestamp":"2026-11-04T12:37:00.000Z","type":"user","content":[{"text":"what is in dump.go?"}]}`,
		`{"id":"g1","timestamp":"2026-11-04T12:37:05.000Z","type":"gemini","content":"","thoughts":[],"tokens":{"input":10},"model":"gemini-9-secret"}`,
		`{"id":"g1","timestamp":"2026-11-04T12:37:05.000Z","type":"gemini","content":"It filters secrets.","thoughts":[{"subject":"Reading","description":"open dump.go"}],"toolCalls":[{"id":"c1","name":"read_file","args":{"path":"dump.go"},"result":[{"functionResponse":{"response":{"output":"package crossmem"}}}],"resultDisplay":"package crossmem","status":"success"}],"tokens":{"input":22991,"output":31,"total":24743},"model":"gemini-9-secret"}`,
		`{"id":"i1","timestamp":"2026-11-04T12:37:06.000Z","type":"info","content":"Request cancelled."}`,
	))
	// An older release: one JSON document, no .project_root, folder named in projects.json.
	mustWrite(t, filepath.Join(home, "projects.json"), `{"projects":{"`+jsonText(legacy)+`":"legacy"}}`)
	mustWrite(t, filepath.Join(root, "legacy", "chats", "session-2026-10-01T09-00-aaaabbbb.json"), `{"sessionId":"aaaabbbb-0000-0000-0000-000000000000","startTime":"2026-10-01T09:00:00Z","lastUpdated":"2026-10-01T09:01:00Z","messages":[{"id":"u","timestamp":"2026-10-01T09:00:10Z","type":"user","content":"old question"},{"id":"g","timestamp":"2026-10-01T09:00:20Z","type":"gemini","content":"old answer","model":"gemini-9-secret"}]}`)
	c := newTestClient(t, map[string]string{"gemini:chats": root})

	sessions, err := c.listSessions(ListOptions{Provider: "gemini", CWD: work, Limit: 10, Questions: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Ref != "gemini:50bb0982-13e5-428e-8af1-b2a61e8ddbbb" || sessions[0].FirstQuestion != "what is in dump.go?" {
		t.Fatalf("unexpected sessions %#v", sessions)
	}
	old, err := c.listSessions(ListOptions{Provider: "gemini", CWD: legacy, Limit: 10})
	if err != nil || len(old) != 1 || old[0].ID != "aaaabbbb-0000-0000-0000-000000000000" {
		t.Fatalf("legacy .json chat via projects.json: %#v %v", old, err)
	}
	if s, err := c.resolveRef(old[0].Ref); err != nil || s.Path != old[0].Path {
		t.Fatalf("resolveRef legacy = %#v %v", s, err)
	}

	recs, _, out := exportFor(t, c, ConvExportOptions{Provider: "gemini", CWD: work})
	if len(recs) != 1 {
		t.Fatalf("want 1 record (header, session_context, info dropped), got %d:\n%s", len(recs), out)
	}
	r := recs[0]
	if r.Q != "what is in dump.go?" || r.A != "It filters secrets." || r.Time != "2026-11-04T12:37:00Z" {
		t.Fatalf("record = %#v", r)
	}
	roles := []string{}
	for _, m := range r.Messages {
		roles = append(roles, m.Role+":"+m.Name)
	}
	if got := strings.Join(roles, ","); got != "user:,thinking:,tool:read_file,tool:result,assistant:" {
		t.Fatalf("messages = %s (the updated copy of g1 must win, once)", got)
	}
	assertNoLeak(t, out, "gemini-9-secret", "session_context", "This is the Gemini CLI", "24743", "tokens", "Request cancelled")

	legacyRecs, _, _ := exportFor(t, c, ConvExportOptions{Provider: "gemini", CWD: legacy})
	if len(legacyRecs) != 1 || legacyRecs[0].Q != "old question" || legacyRecs[0].A != "old answer" {
		t.Fatalf("legacy records = %#v", legacyRecs)
	}
}

func protoTS(secs int64) []byte {
	inner := binary.AppendUvarint([]byte{0x08}, uint64(secs))
	inner = append(inner, 0x10)
	inner = binary.AppendUvarint(inner, 5)
	out := append([]byte{0x0A}, byte(len(inner)))
	return append(append(out, inner...), 0x18, 0x04)
}

func writeAntigravityStore(t *testing.T, dir string, work string) string {
	t.Helper()
	summaries := filepath.Join(dir, "conversation_summaries.db")
	if err := os.MkdirAll(filepath.Join(dir, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", summaries)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`create table conversation_summaries (conversation_id text primary key, title text not null default '', preview text not null default '', step_count integer not null default 0, last_modified_time datetime not null, workspace_uris text not null, agent_name text not null default '', parent_conversation_id text not null default '')`,
		`create table conversations_fts_content (id integer primary key, c0, c1, c2, c3, c4, c5, c6, c7, c8, c9, c10, c11, c12, c13, c14)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	slashed := filepath.ToSlash(work)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	uri := `["file://` + strings.ReplaceAll(slashed, " ", "%20") + `"]`
	mustExec := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`insert into conversation_summaries values (?,?,?,?,?,?,?,?)`, "conv-1", "Fix the loader", "", 0, "2026-12-02 06:21:54.295465+00:00", uri, "secret-agent-name", "")
	mustExec(`insert into conversation_summaries values (?,?,?,?,?,?,?,?)`, "conv-sub", "", "", 2, "2026-12-02 06:22:00+00:00", uri, "", "conv-1")
	mustExec(`insert into conversation_summaries values (?,?,?,?,?,?,?,?)`, "conv-empty", "never indexed", "", 0, "2026-12-03 00:00:00+00:00", uri, "", "")
	user := "first question\nsecond question"
	agent := "\nfirst answer\n\nsecond answer"
	// The index row c1 = -1 holds only metadata; real chunks start at 0.
	mustExec(`insert into conversations_fts_content (c0, c1, c8, c9, c13, c14) values ('conv-1', -1, '', '', '', '')`)
	mustExec(`insert into conversations_fts_content (c0, c1, c8, c9, c13, c14) values (?, 0, ?, ?, ?, ?)`,
		"conv-1", "[[0,0],[4,15]]", "[[1,0],[2,1],[3,14],[5,15]]", user, agent)
	mustExec(`insert into conversations_fts_content (c0, c1, c8, c9, c13, c14) values (?, 0, ?, ?, ?, ?)`,
		"conv-sub", "[[0,0]]", "[[1,0]]", "sub question", "sub answer")

	steps, err := sql.Open("sqlite", filepath.Join(dir, "conversations", "conv-1.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer steps.Close()
	if _, err := steps.Exec(`create table steps (idx integer primary key, step_type integer, metadata blob, step_payload blob)`); err != nil {
		t.Fatal(err)
	}
	for idx, secs := range []int64{1796181498, 1796181500, 1796181501, 1796181502, 1796181600, 1796181610} {
		if _, err := steps.Exec(`insert into steps (idx, step_type, metadata) values (?, 14, ?)`, idx, protoTS(secs)); err != nil {
			t.Fatal(err)
		}
	}
	return summaries
}

func TestAntigravityListLoadExport(t *testing.T) {
	work := filepath.Join(t.TempDir(), "my repo")
	summaries := writeAntigravityStore(t, filepath.Join(t.TempDir(), "antigravity-cli"), work)
	c := newTestClient(t, map[string]string{"agy:sqlite-sessions": summaries})

	sessions, err := c.listSessions(ListOptions{Provider: "antigravity", CWD: work, Limit: 10, Questions: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("want only the indexed top-level conversation, got %#v", sessions)
	}
	s := sessions[0]
	if s.Ref != "agy:conv-1" || s.Workspace != work || s.Title != "Fix the loader" || s.FirstQuestion != "first question" || s.LastQuestion != "second question" {
		t.Fatalf("unexpected session %#v", s)
	}
	if want := time.Date(2026, 12, 2, 6, 21, 54, 295465000, time.UTC); !s.Modified.Equal(want) {
		t.Fatalf("modified = %v, want %v", s.Modified, want)
	}
	withSubs, _ := c.listSessions(ListOptions{Provider: "antigravity", CWD: work, Limit: 10, IncludeSubagents: true})
	if len(withSubs) != 2 || withSubs[0].Parent != "agy:conv-1" {
		t.Fatalf("subagent listing = %#v", withSubs)
	}
	if _, err := c.resolveRef("antigravity:conv-1"); err != nil {
		t.Fatal(err)
	}
	both, _ := c.listSessions(ListOptions{Provider: "all", CWD: work, Limit: 10})
	if len(both) != 1 {
		t.Fatalf("the store is read once under all, got %#v", both)
	}

	recs, _, out := exportFor(t, c, ConvExportOptions{Provider: "antigravity", CWD: work})
	if len(recs) != 2 {
		t.Fatalf("want 2 records, got %d:\n%s", len(recs), out)
	}
	if recs[0].Q != "first question" || recs[0].A != "first answer" || recs[0].Time != "2026-12-02T03:18:18Z" {
		t.Fatalf("record 0 = %#v", recs[0])
	}
	if recs[1].Q != "second question" || recs[1].A != "second answer" || recs[1].Time != "2026-12-02T03:20:00Z" {
		t.Fatalf("record 1 = %#v (times come from step metadata)", recs[1])
	}
	assertNoLeak(t, out, "secret-agent-name")
}

func TestSlimExportMatchesFullWithoutMessages(t *testing.T) {
	work := filepath.Join(t.TempDir(), "repo")
	grokRoot := filepath.Join(t.TempDir(), "grok")
	writeGrokSession(t, grokRoot, work, "grok-slim")
	kimiRoot := filepath.Join(t.TempDir(), "kimi")
	writeKimiSession(t, kimiRoot, work, "session_slim", `{"createdAt":"2026-10-01T00:00:00Z","workDir":"`+jsonText(work)+`"}`)
	claudeRoot := filepath.Join(t.TempDir(), "claude")
	mustWrite(t, filepath.Join(claudeRoot, "-repo", "claude-slim.jsonl"), jsonLines(
		`{"type":"user","cwd":"`+jsonText(work)+`","timestamp":"2026-11-01T00:00:00Z","message":{"content":"run the tests"}}`,
		`{"type":"assistant","timestamp":"2026-11-01T00:00:01Z","message":{"content":[{"type":"thinking","thinking":"go test"},{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}},{"type":"text","text":"Running them."}]}}`,
		`{"type":"user","timestamp":"2026-11-01T00:00:02Z","toolUseResult":"ok all","message":{"content":[{"type":"tool_result","content":"ok all"}]}}`,
		`{"type":"assistant","timestamp":"2026-11-01T00:00:03Z","message":{"content":[{"type":"text","text":"All green."}]}}`,
	))
	ocPath := filepath.Join(t.TempDir(), "opencode", "opencode.db")
	mustWriteOpenCodeDB(t, ocPath, true, []ocSession{{id: "ses_slim", directory: work, title: "slim", updated: 1793000000000, question: "oc question", answer: "oc answer"}})
	c := newTestClient(t, map[string]string{
		"grok:sessions":            grokRoot,
		"kimi:sessions":            kimiRoot,
		"claude:jsonl-projects":    claudeRoot,
		"opencode:sqlite-sessions": ocPath,
	})

	full, _, _ := exportFor(t, c, ConvExportOptions{CWD: work})
	slim, raws, out := exportFor(t, c, ConvExportOptions{CWD: work, Slim: true})
	key := func(r QARecord) string { return r.SessionID + "|" + r.Time + "|" + r.Folder + "|" + r.Q + "|" + r.A }
	want := map[string]bool{}
	for _, r := range full {
		if r.Q != "" || r.A != "" {
			want[key(r)] = true
		}
	}
	if len(slim) != len(want) || len(slim) < 5 {
		t.Fatalf("slim has %d records, full has %d with text:\n%s", len(slim), len(want), out)
	}
	for i, r := range slim {
		if !want[key(r)] {
			t.Fatalf("slim record differs from full: %#v", r)
		}
		if _, ok := raws[i]["messages"]; ok {
			t.Fatalf("slim record %d still has a messages key", i)
		}
	}
	assertNoLeak(t, out, "go test ./...", "ok all", "read_file", "list.go")
}

func TestIncrementalExportMergesWithoutDuplicates(t *testing.T) {
	work := filepath.Join(t.TempDir(), "repo")
	kimiRoot := filepath.Join(t.TempDir(), "kimi")
	writeKimiSession(t, kimiRoot, work, "session_grow", `{"createdAt":"2026-10-01T00:00:00Z","workDir":"`+jsonText(work)+`"}`)
	ocPath := filepath.Join(t.TempDir(), "opencode", "opencode.db")
	mustWriteOpenCodeDB(t, ocPath, true, []ocSession{{id: "ses_old", directory: work, title: "old", updated: 1700000000000, question: "old question", answer: "old answer"}})
	devinPath := filepath.Join(t.TempDir(), "devin", "sessions.db")
	mustWriteDevinDB(t, devinPath, work, "sess-devin", "devin question", "devin answer")
	c := newTestClient(t, map[string]string{"kimi:sessions": kimiRoot, "opencode:sqlite-sessions": ocPath, "devin:sqlite-sessions": devinPath})
	out := t.TempDir()

	first, err := c.exportConversations(ConvExportOptions{CWD: work, Out: out, Incremental: true})
	if err != nil {
		t.Fatal(err)
	}
	if first.Added == nil || *first.Added != first.QAPairs || first.QAPairs < 3 {
		t.Fatalf("first incremental run must write everything: %#v", first)
	}
	state := readState(t, out)
	if state.IsZero() {
		t.Fatal("no export-state.json written")
	}

	// The Kimi session grows by one turn; nothing else changes.
	wire := filepath.Join(kimiRoot, "wd_repo_abc123", "session_grow", "agents", "main", "wire.jsonl")
	f, err := os.OpenFile(wire, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(jsonLines(
		`{"type":"context.append_message","agentId":"main","message":{"role":"user","content":[{"type":"text","text":"and the next step?"}],"origin":{"kind":"user"}},"time":1793000009000}`,
		`{"type":"context.append_loop_event","agentId":"main","event":{"type":"content.part","part":{"type":"text","text":"Export it."}},"time":1793000009500}`,
	))
	f.Close()
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(wire, later, later); err != nil {
		t.Fatal(err)
	}
	// The OpenCode session grows too, which moves its modified time.
	db, err := sql.Open("sqlite", ocPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`insert into message values ('ses_old-m9', 'ses_old', 1700000009000, '{"role":"user"}')`,
		`insert into part values ('ses_old-m9-p', 'ses_old-m9', 'ses_old', 1700000009000, '{"type":"text","text":"follow-up question"}')`,
		`update session set time_updated = ` + fmt.Sprint(later.UnixMilli()) + ` where id = 'ses_old'`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	second, err := c.exportConversations(ConvExportOptions{CWD: work, Out: out, Incremental: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.Sessions < 2 || second.Added == nil || *second.Added != 2 {
		t.Fatalf("second run: want the two grown sessions and exactly one new pair each, got sessions=%d added=%v", second.Sessions, *second.Added)
	}
	recs, _ := readQA(t, filepath.Join(out, "qa.jsonl"))
	seen := map[string]int{}
	for _, r := range recs {
		seen[qaKey(r)]++
		if seen[qaKey(r)] > 1 {
			t.Fatalf("duplicate pair after incremental merge: %#v", r)
		}
	}
	if len(recs) != first.QAPairs+2 {
		t.Fatalf("want the first export plus two new pairs, got %d records", len(recs))
	}
	if !readState(t, out).After(state) {
		t.Fatal("state file was not advanced")
	}

	// An explicit since in the future keeps nothing and leaves the file intact.
	third, err := c.exportConversations(ConvExportOptions{CWD: work, Out: out, Incremental: true, Since: "2999-01-01"})
	if err != nil {
		t.Fatal(err)
	}
	if third.Sessions != 0 || *third.Added != 0 {
		t.Fatalf("future cutoff: %#v", third)
	}
	if again, _ := readQA(t, filepath.Join(out, "qa.jsonl")); len(again) != len(recs) {
		t.Fatalf("an incremental run must merge, not replace: %d -> %d records", len(recs), len(again))
	}
}

func readState(t *testing.T, out string) time.Time {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(out, exportStateName))
	if err != nil {
		return time.Time{}
	}
	var st exportState
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return parseStamp(st.LastExport)
}

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Time{
		"2026-12-01":           time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		"2026-12-01T05:30:00Z": time.Date(2026, 12, 1, 5, 30, 0, 0, time.UTC),
		"36h":                  now.Add(-36 * time.Hour),
		"7d":                   now.Add(-7 * 24 * time.Hour),
		"2w":                   now.Add(-14 * 24 * time.Hour),
	} {
		got, day, err := parseSince(in, now)
		if err != nil || !got.Equal(want) || day != (in == "2026-12-01") {
			t.Fatalf("parseSince(%q) = %v, %v, %v; want %v", in, got, day, err, want)
		}
	}
	if _, _, err := parseSince("yesterday", now); err == nil {
		t.Fatal("want an error for an unparseable cutoff")
	}
}

// qaLine is one line of a qa.jsonl written by an earlier run.
func qaLine(t *testing.T, id, at, q, a string) string {
	t.Helper()
	line, err := marshalLine(QARecord{SessionID: id, Time: at, Q: q, A: a})
	if err != nil {
		t.Fatal(err)
	}
	return string(line)
}

func TestMergeExport(t *testing.T) {
	const at, later = "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z"
	long := strings.Repeat("x", 2<<20)
	cases := map[string]struct {
		provider   string
		old, fresh []string
		want       []string
		added      int
	}{
		"a grown answer replaces its line": {
			provider: "claude",
			old:      []string{qaLine(t, "s", at, "q", "part"), qaLine(t, "other", at, "q", "a")},
			fresh:    []string{qaLine(t, "s", at, "q", "part and the rest"), qaLine(t, "s", later, "q2", "a2")},
			want:     []string{qaLine(t, "s", at, "q", "part and the rest"), qaLine(t, "other", at, "q", "a"), qaLine(t, "s", later, "q2", "a2")},
			added:    1,
		},
		"compacted turns stay and a cut answer does not overwrite": {
			provider: "grok",
			old:      []string{qaLine(t, "s", at, "gone", "a"), qaLine(t, "s", later, "q", "all of the answer")},
			fresh:    []string{qaLine(t, "s", later, "q", "all of")},
			want:     []string{qaLine(t, "s", at, "gone", "a"), qaLine(t, "s", later, "q", "all of the answer")},
		},
		"antigravity questions clipped by the index": {
			provider: "agy",
			old:      []string{qaLine(t, "s", at, "estion", "a")},
			fresh:    []string{qaLine(t, "s", at, "question", "a")},
			want:     []string{qaLine(t, "s", at, "question", "a")},
		},
		"copilot turns that carry no time of their own": {
			provider: "copilot",
			old:      []string{qaLine(t, "s", at, "q", "a")},
			fresh:    []string{qaLine(t, "s", later, "q", "a")},
			want:     []string{qaLine(t, "s", later, "q", "a")},
		},
		"elsewhere the same question at another time is another turn": {
			provider: "claude",
			old:      []string{qaLine(t, "s", at, "continue", "a")},
			fresh:    []string{qaLine(t, "s", later, "continue", "b")},
			want:     []string{qaLine(t, "s", at, "continue", "a"), qaLine(t, "s", later, "continue", "b")},
			added:    1,
		},
		"a repeated turn is written once, with its answer": {
			provider: "codex",
			fresh:    []string{qaLine(t, "s", at, "q", ""), qaLine(t, "s", at, "q", "a")},
			want:     []string{qaLine(t, "s", at, "q", "a")},
			added:    1,
		},
		"a very long line is kept whole": {
			provider: "claude",
			old:      []string{qaLine(t, "old", at, "q", long)},
			fresh:    []string{qaLine(t, "s", at, "q", "a")},
			want:     []string{qaLine(t, "old", at, "q", long), qaLine(t, "s", at, "q", "a")},
			added:    1,
		},
	}
	c := newTestClient(t, map[string]string{})
	for name, tc := range cases {
		dir := t.TempDir()
		dest, fresh := filepath.Join(dir, "qa.jsonl"), filepath.Join(dir, "fresh")
		if tc.old != nil {
			mustWrite(t, dest, strings.Join(tc.old, ""))
		}
		// Left behind by a run that was killed.
		mustWrite(t, dest+".new", "half a li")
		mustWrite(t, fresh, strings.Join(tc.fresh, ""))
		session := Session{ID: "s", Provider: tc.provider}
		added, err := c.mergeExport(fresh, dest, []Session{session}, false)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, _ := os.ReadFile(dest)
		if added != tc.added || string(got) != strings.Join(tc.want, "") {
			t.Fatalf("%s: added %d, got %.300s", name, added, got)
		}
		if _, err := c.mergeExport(fresh, dest, []Session{session}, false); err != nil {
			t.Fatal(err)
		}
		if again, _ := os.ReadFile(dest); string(again) != string(got) {
			t.Fatalf("%s: merging twice changed the file", name)
		}
	}
}

func TestClientExportImportAndPairs(t *testing.T) {
	work := filepath.Join(t.TempDir(), "repo")
	kimiRoot := filepath.Join(t.TempDir(), "kimi")
	writeKimiSession(t, kimiRoot, work, "session_lib", `{"createdAt":"2026-10-01T00:00:00Z","workDir":"`+jsonText(work)+`"}`)
	c := newTestClient(t, map[string]string{"kimi:sessions": kimiRoot})
	ctx := context.Background()
	out := t.TempDir()

	res, err := c.Export(ctx, ConvExportOptions{CWD: work, Out: out})
	if err != nil || res.QAPairs != 1 {
		t.Fatalf("Export = %#v, %v", res, err)
	}
	imp, err := c.Import(ctx, ConvImportOptions{In: res.QAFile, Out: t.TempDir(), Merge: true})
	if err != nil || imp.Added != 1 {
		t.Fatalf("Import = %#v, %v", imp, err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	empty := t.TempDir()
	if _, err := c.Export(canceled, ConvExportOptions{CWD: work, Out: empty}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Export = %v", err)
	}
	if _, err := c.Import(canceled, ConvImportOptions{In: res.QAFile, Out: empty}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Import = %v", err)
	}
	if left, _ := os.ReadDir(empty); len(left) != 0 {
		t.Fatalf("canceled calls left %v", left)
	}

	var got []QARecord
	pairs, err := c.ExportPairs(ctx, ConvExportOptions{CWD: work, Slim: true}, func(r QARecord) error {
		got = append(got, r)
		if _, err := c.List(ctx, ListOptions{}); !errors.Is(err, ErrInCallback) {
			t.Errorf("List inside the callback = %v, want ErrInCallback", err)
		}
		if _, err := ListSessions(ListOptions{}); !errors.Is(err, ErrInCallback) {
			t.Errorf("ListSessions inside the callback = %v, want ErrInCallback", err)
		}
		return nil
	})
	if err != nil || pairs.QAPairs != 1 || len(got) != 1 || got[0].A != "Run crossmem list." || got[0].Messages != nil {
		t.Fatalf("ExportPairs = %#v, %v, %#v", pairs, err, got)
	}
	stop := errors.New("enough")
	if _, err := c.ExportPairs(ctx, ConvExportOptions{CWD: work}, func(QARecord) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("callback error = %v", err)
	}
	// The gate was released.
	if _, err := c.List(ctx, ListOptions{Provider: "kimi"}); err != nil {
		t.Fatal(err)
	}
}

// A store that cannot be read must not be counted as synced.
func TestIncrementalKeepsSyncPointWhenAStoreFails(t *testing.T) {
	db := filepath.Join(t.TempDir(), "devin", "sessions.db")
	mustWrite(t, db, "this is not a database")
	c := newTestClient(t, map[string]string{"devin:sqlite-sessions": db})
	out := t.TempDir()
	if _, err := c.exportConversations(ConvExportOptions{Provider: "devin", Out: out, Incremental: true}); err != nil {
		t.Fatal(err)
	}
	if !readState(t, out).IsZero() {
		t.Fatal("the sync point moved past a store that was not read")
	}
}

func TestExportSinceKeepsPairsAndReplaces(t *testing.T) {
	work := filepath.Join(t.TempDir(), "repo")
	kimiRoot := filepath.Join(t.TempDir(), "kimi")
	writeKimiSession(t, kimiRoot, work, "session_since", `{"createdAt":"2026-10-01T00:00:00Z","workDir":"`+jsonText(work)+`"}`)
	c := newTestClient(t, map[string]string{"kimi:sessions": kimiRoot})
	// The turn is at 2026-10-26T07:33:21Z.
	for since, want := range map[string]int{
		"2026-10-26": 1, "2026-10-27": 0, "2026-10-26T07:33:21Z": 1, "2026-10-26T07:33:22Z": 0,
	} {
		out := t.TempDir()
		mustWrite(t, filepath.Join(out, "qa.jsonl"), qaLine(t, "earlier", "2020-01-01T00:00:00Z", "q", "a"))
		res, err := c.exportConversations(ConvExportOptions{CWD: work, Out: out, Since: since})
		if err != nil {
			t.Fatal(err)
		}
		recs, _ := readQA(t, res.QAFile)
		if len(recs) != want || res.Added != nil {
			t.Fatalf("since %s: %d records, added %v; want %d", since, len(recs), res.Added, want)
		}
	}
}

// cancelAfter is a context that becomes canceled after its Err has been asked a
// number of times: a way to cancel in the middle of a run.
type cancelAfter struct {
	context.Context
	left *atomic.Int64
}

func (c cancelAfter) Err() error {
	if c.left.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

func TestCancelWhileExportingLeavesNothingBehind(t *testing.T) {
	work := filepath.Join(t.TempDir(), "repo")
	kimiRoot := filepath.Join(t.TempDir(), "kimi")
	writeKimiSession(t, kimiRoot, work, "session_cancel", `{"createdAt":"2026-10-01T00:00:00Z","workDir":"`+jsonText(work)+`"}`)
	c := newTestClient(t, map[string]string{"kimi:sessions": kimiRoot})
	out := t.TempDir()
	before := qaLine(t, "earlier", "2020-01-01T00:00:00Z", "q", "a")
	mustWrite(t, filepath.Join(out, "qa.jsonl"), before)

	// Cancel at each point a run asks, until one gets through.
	for _, incremental := range []bool{true, false} {
		canceled := 0
		for n := int64(0); ; n++ {
			left := &atomic.Int64{}
			left.Store(n)
			_, err := c.Export(cancelAfter{context.Background(), left}, ConvExportOptions{CWD: work, Out: out, Incremental: incremental})
			if err == nil {
				break
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("after %d checks: %v", n, err)
			}
			canceled++
			got, _ := os.ReadFile(filepath.Join(out, "qa.jsonl"))
			files, _ := os.ReadDir(out)
			if string(got) != before || len(files) != 1 {
				t.Fatalf("after %d checks: %d files, qa.jsonl = %q", n, len(files), got)
			}
		}
		if canceled < 5 {
			t.Fatalf("only %d points of cancellation", canceled)
		}
		mustWrite(t, filepath.Join(out, "qa.jsonl"), before)
		_ = os.Remove(filepath.Join(out, exportStateName))
	}
}
