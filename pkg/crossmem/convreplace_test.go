package crossmem

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReplaceRules(t *testing.T) {
	tests := []struct {
		name, rule, in, want string
		count                int
	}{
		{"case-insensitive alternation", "jane doe|jane=>USER", "Jane Doe and JANE", "USER and USER", 2},
		{"case-sensitive on request", "(?-i)Jane=>USER", "Jane jane", "USER jane", 1},
		{"group", `/(Users|home)/[^/\s"]+=>/$1/USER`, "/Users/jane/code /home/jane/x", "/Users/USER/code /home/USER/x", 2},
		{"braced group before a letter", "(a)b=>${1}st", "ab", "ast", 1},
		{"literal dollar", "price=>$$5", "price", "$5", 1},
		{"empty TO deletes", "secret=>", "a secret b", "a  b", 1},
		{"spaces around the separator", "jane => USER", "jane", "USER", 1},
		{"escaped separator in FROM", `a\=>b=>c`, "a=>b", "c", 1},
		{"separator in TO needs no escape", "arrow=>a=>b", "arrow", "a=>b", 1},
		{"escaped backslash before the separator", `C:\\=>D:`, `C:\x`, "D:x", 1},
		{"no match", "jane=>USER", "nobody", "nobody", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule, err := parseReplaceRule(tt.rule)
			if err != nil {
				t.Fatal(err)
			}
			got, n := rule.apply(tt.in)
			if got != tt.want || n != tt.count {
				t.Fatalf("apply(%q) = %q, %d; want %q, %d", tt.in, got, n, tt.want, tt.count)
			}
		})
	}
}

func TestReplaceRulesRejected(t *testing.T) {
	for _, rule := range []string{"no separator", `only\=>escaped`, "=>x", "(=>x", "x*=>y", "a=>$1", "(a)=>$1st", "(a)=>${name}"} {
		if _, err := parseReplaceRule(rule); err == nil {
			t.Errorf("%q: want an error", rule)
		}
	}
}

func TestReadReplaceFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.txt")
	body := "\ufeff# names\r\njane=>USER\r\n\n  # indented comment\n\\#42 => ISSUE\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, err := ReadReplaceFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"jane=>USER", `\#42 => ISSUE`}; !reflect.DeepEqual(rules, want) {
		t.Fatalf("rules = %q, want %q", rules, want)
	}
	if err := os.WriteFile(path, []byte("# ok\njane\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadReplaceFile(path); err == nil || !strings.Contains(err.Error(), "rules.txt:2:") {
		t.Fatalf("err = %v, want the file and line", err)
	}
}

// replaceFixture is one pair whose name appears in every written text field.
func replaceFixture(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	body := `{"type":"user","sessionId":"jane-1","cwd":"/Users/jane/repo","timestamp":"2026-12-01T00:00:00Z","message":{"role":"user","content":[{"type":"text","text":"Jane asks about /Users/jane/repo"}]}}
{"type":"assistant","sessionId":"jane-1","cwd":"/Users/jane/repo","timestamp":"2026-12-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"jane wants a listing"},{"type":"text","text":"hello Jane"},{"type":"tool_use","id":"t1","name":"mcp__jane__ls","input":{"path":"/Users/jane/repo"}}]}}
{"type":"user","sessionId":"jane-1","cwd":"/Users/jane/repo","timestamp":"2026-12-01T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"/Users/jane/repo/main.go"}]}}
`
	useClaudeStore(t, root, body)
}

func TestExportReplacesEverywhere(t *testing.T) {
	replaceFixture(t)
	rules := []string{"/Users/jane=>/Users/USER", "jane=>NAME", "NAME=>PERSON", "s1=>x"}
	res, err := ExportConversations(ConvExportOptions{Provider: "claude", Out: t.TempDir(), Replace: rules})
	if err != nil {
		t.Fatal(err)
	}
	var rec QARecord
	if err := json.Unmarshal([]byte(readFile(t, res.QAFile)), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Folder != "/Users/USER/repo" || rec.Q != "PERSON asks about /Users/USER/repo" || rec.A != "hello PERSON" {
		t.Fatalf("record = %+v", rec)
	}
	if rec.SessionID != "s1" {
		t.Fatalf("sessionId must not be rewritten: %q", rec.SessionID)
	}
	roles := map[string]bool{}
	for _, m := range rec.Messages {
		roles[m.Role] = true
		if strings.Contains(strings.ToLower(m.Name+m.Content), "jane") {
			t.Errorf("message still holds the name: %+v", m)
		}
	}
	for _, role := range []string{"user", "assistant", "thinking", "tool"} {
		if !roles[role] {
			t.Errorf("fixture lost its %s message: %+v", role, rec.Messages)
		}
	}
	// Rules run in order, so the third rewrites every result of the second.
	got := res.Replaced
	if len(got) != 4 || got[0].Count == 0 || got[1].Count == 0 || got[2].Count != got[1].Count || got[3] != (ConvReplaceCount{Rule: "s1=>x"}) {
		t.Fatalf("replaced = %+v", got)
	}
	if res.Dropped != nil {
		t.Fatalf("replacing is not a drop filter: %+v", res.Dropped)
	}

	chat, err := ExportConversations(ConvExportOptions{Provider: "claude", Out: t.TempDir(), Format: ExportFormatChat, Replace: rules})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"messages":[{"role":"user","content":"PERSON asks about /Users/USER/repo"},{"role":"assistant","content":"hello PERSON"}]}` + "\n"
	if body := readFile(t, chat.QAFile); body != want {
		t.Fatalf("train.jsonl = %s\nwant %s", body, want)
	}
	// Only the text chat writes is counted: one path in q, one name each in q and a.
	if chat.Replaced[0].Count != 1 || chat.Replaced[1].Count != 2 {
		t.Fatalf("chat replaced = %+v", chat.Replaced)
	}
}

func TestExportReplacesBeforeDropFilters(t *testing.T) {
	replaceFixture(t)
	export := func(opts ConvExportOptions) ConvExportResult {
		t.Helper()
		opts.Provider, opts.Out, opts.Format = "claude", t.TempDir(), ExportFormatChat
		res, err := ExportConversations(opts)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := export(ConvExportOptions{Replace: []string{"jane=>USER"}, Exclude: []string{"(?i)jane"}}); res.QAPairs != 1 {
		t.Fatalf("exclude must see the replaced text: %+v", res)
	}
	res := export(ConvExportOptions{Replace: []string{"jane=>USER"}, Exclude: []string{"USER"}})
	if res.QAPairs != 0 || res.Dropped.Exclude != 1 || res.Replaced[0].Count != 0 {
		t.Fatalf("dropped pairs must not count as replaced: %+v", res)
	}
	if res := export(ConvExportOptions{Replace: []string{"hello jane=>"}}); res.Dropped.Empty != 1 {
		t.Fatalf("an answer replaced away is empty: %+v", res)
	}
	if res := export(ConvExportOptions{Replace: []string{"hello jane=>ok"}, MinChars: 5}); res.Dropped.MinChars != 1 {
		t.Fatalf("min chars must measure the replaced answer: %+v", res)
	}
}
