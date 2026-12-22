package crossmem

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// exportFixture is a default client over one Claude transcript holding five
// questions: 1, 5 and 10 December, a test prompt, and one with no answer.
func exportFixture(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	turn := func(role, stamp, text string) string {
		line, err := json.Marshal(map[string]any{
			"type": role, "sessionId": "s1", "cwd": "/work/repo", "timestamp": stamp,
			"message": map[string]any{"role": role, "model": "claude-opus-x", "content": []any{map[string]any{"type": "text", "text": text}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(line) + "\n"
	}
	body := turn("user", "2026-12-01T00:00:00Z", "add a retry flag") +
		turn("assistant", "2026-12-01T00:00:05Z", "added <--retry> to the client") +
		turn("user", "2026-12-05T10:00:00Z", "yes") +
		turn("assistant", "2026-12-05T10:00:05Z", "done, the tests pass now") +
		turn("user", "2026-12-10T23:59:59Z", "why does the build fail") +
		turn("assistant", "2026-12-10T23:59:59Z", "a missing import in main") +
		turn("user", "2026-12-11T09:00:00Z", "Reply with exactly PONG and nothing else") +
		turn("assistant", "2026-12-11T09:00:05Z", "PONG PONG PONG") +
		turn("user", "2026-12-12T09:00:00Z", "a question nobody answered")
	useClaudeStore(t, root, body)
}

// useClaudeStore writes body as one transcript under root and points the
// default client at it.
func useClaudeStore(t *testing.T, root, body string) {
	t.Helper()
	path := filepath.Join(root, "-work-repo", "s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "config.json")
	stores, err := json.Marshal(map[string]any{"stores": map[string]string{"claude": root}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, stores, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CROSSMEM_CONFIG", config)
	resetConfigForTest(t)
}

func TestExportChatWritesTrainingPairs(t *testing.T) {
	exportFixture(t)
	out := t.TempDir()
	res, err := ExportConversations(ConvExportOptions{Provider: "claude", Out: out, Format: ExportFormatChat})
	if err != nil {
		t.Fatal(err)
	}
	if res.QAFile != filepath.Join(out, "train.jsonl") {
		t.Fatalf("file = %q", res.QAFile)
	}
	if _, err := os.Stat(filepath.Join(out, "qa.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("chat export must not write qa.jsonl: %v", err)
	}
	body := readFile(t, res.QAFile)
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) != 4 || res.QAPairs != 4 {
		t.Fatalf("lines = %d, pairs = %d, want 4\n%s", len(lines), res.QAPairs, body)
	}
	want := `{"messages":[{"role":"user","content":"add a retry flag"},{"role":"assistant","content":"added <--retry> to the client"}]}`
	if lines[0] != want {
		t.Fatalf("line = %s\nwant   %s", lines[0], want)
	}
	if res.Dropped == nil || *res.Dropped != (ConvExportDropped{Empty: 1}) {
		t.Fatalf("dropped = %+v", res.Dropped)
	}
	for _, leaked := range []string{"claude-opus", "sessionId", "/work/repo"} {
		if strings.Contains(body, leaked) {
			t.Fatalf("train.jsonl leaked %q:\n%s", leaked, body)
		}
	}
}

func TestExportFilters(t *testing.T) {
	exportFixture(t)
	tests := []struct {
		name    string
		opts    ConvExportOptions
		qa      int
		dropped ConvExportDropped
	}{
		{"since is inclusive", ConvExportOptions{Since: "2026-12-10"}, 3, ConvExportDropped{Since: 2}},
		{"until is inclusive", ConvExportOptions{Until: "2026-12-10"}, 3, ConvExportDropped{Until: 2}},
		{"one day", ConvExportOptions{Since: "2026-12-05", Until: "2026-12-05"}, 1, ConvExportDropped{Since: 1, Until: 3}},
		{"exclude matches q", ConvExportOptions{Exclude: []string{"^Reply with exactly"}}, 4, ConvExportDropped{Exclude: 1}},
		{"exclude matches a, repeatable", ConvExportOptions{Exclude: []string{"PONG$", "missing import"}}, 3, ConvExportDropped{Exclude: 2}},
		{"min chars checks the answer only", ConvExportOptions{MinChars: 15}, 3, ConvExportDropped{MinChars: 2}},
		{"combined", ConvExportOptions{Since: "2026-12-05", Exclude: []string{"^Reply"}, MinChars: 4}, 2, ConvExportDropped{Since: 1, Exclude: 1, MinChars: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.opts.Provider = "claude"
			tt.opts.Out = t.TempDir()
			res, err := ExportConversations(tt.opts)
			if err != nil {
				t.Fatal(err)
			}
			if res.QAPairs != tt.qa || res.Dropped == nil || *res.Dropped != tt.dropped {
				t.Fatalf("qa: pairs = %d dropped = %+v, want %d %+v", res.QAPairs, res.Dropped, tt.qa, tt.dropped)
			}

			// The same filters apply to chat, which also drops the unanswered pair.
			tt.opts.Format = ExportFormatChat
			chat, err := ExportConversations(tt.opts)
			if err != nil {
				t.Fatal(err)
			}
			d := chat.Dropped
			if d == nil || d.Empty != 1 || chat.QAPairs+d.Empty+d.Since+d.Until+d.Exclude+d.MinChars != 5 {
				t.Fatalf("chat: pairs = %d dropped = %+v", chat.QAPairs, d)
			}
			if got := strings.Count(readFile(t, chat.QAFile), "\n"); got != chat.QAPairs {
				t.Fatalf("chat file has %d lines, result says %d", got, chat.QAPairs)
			}
		})
	}
}

func TestExportDefaultIsUnfilteredQA(t *testing.T) {
	exportFixture(t)
	res, err := ExportConversations(ConvExportOptions{Provider: "claude", Out: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if res.QAPairs != 5 || res.Dropped != nil || filepath.Base(res.QAFile) != "qa.jsonl" {
		t.Fatalf("result = %+v", res)
	}
}

func TestExportRejectsBadOptions(t *testing.T) {
	exportFixture(t)
	for _, opts := range []ConvExportOptions{
		{Format: "csv"},
		{Since: "12/01/2026"},
		{Until: "2026-13-01"},
		{Since: "2026-12-10", Until: "2026-12-01"},
		{Exclude: []string{"("}},
		{MinChars: -1},
		{Replace: []string{"no separator"}},
	} {
		opts.Out = filepath.Join(t.TempDir(), "out")
		if _, err := ExportConversations(opts); err == nil {
			t.Errorf("%+v: want an error", opts)
		}
		if _, err := os.Stat(opts.Out); !os.IsNotExist(err) {
			t.Errorf("%+v: a rejected export must not create the output directory", opts)
		}
	}
}
