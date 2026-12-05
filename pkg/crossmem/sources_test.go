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
