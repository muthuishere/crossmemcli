package crossmem

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	dir := filepath.Join(root, strings.ReplaceAll(cwd, "/", "%2F"), id)
	mustWrite(t, filepath.Join(dir, "summary.json"), `{"info":{"id":"`+id+`","cwd":"`+cwd+`"},"generated_title":"Fix the exporter","created_at":"2026-11-01T10:00:00Z","updated_at":"2026-11-01T10:05:00Z","current_model_id":"grok-9-secret-model","agent_name":"grok-build-plan"}`)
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
	writeKimiSession(t, root, work, "session_v1", `{"createdAt":"2026-10-01T00:00:00Z","updatedAt":"2026-10-01T00:00:00Z","title":"New Session","isCustomTitle":false,"workDir":"`+work+`"}`)
	writeKimiSession(t, root, work, "session_v2", `{"id":"session_v2","version":2,"cwd":"`+work+`","createdAt":1793000000000,"updatedAt":1793000003000,"isCustomTitle":false}`)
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
	mustWrite(t, filepath.Join(home, "projects.json"), `{"projects":{"`+legacy+`":"legacy"}}`)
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
