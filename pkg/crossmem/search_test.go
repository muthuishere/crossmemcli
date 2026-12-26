package crossmem

import (
	"strings"
	"testing"
)

func TestMatchTurnAllTermsAndRedaction(t *testing.T) {
	qa := QARecord{Q: "why is npm publish failing", A: "set API_KEY=abcdef123456789 then retry npm publish", Time: "2026-12-01T10:00:00Z"}
	hit, ok := matchTurn(qa, []string{"npm", "publish"})
	if !ok {
		t.Fatal("expected a match")
	}
	if strings.Contains(hit.Snippet, "abcdef123456789") || strings.Contains(hit.Question, "abcdef") {
		t.Fatalf("secret leaked: %q", hit.Snippet)
	}
	if _, ok := matchTurn(qa, []string{"npm", "kubernetes"}); ok {
		t.Fatal("a missing word must not match")
	}
}

func TestRedactSecrets(t *testing.T) {
	for _, in := range []string{
		"token sk-abcdefghijklmnopqrstuv",
		"ghp_abcdefghijklmnopqrstuvwxyz0123",
		"password: hunter2hunter2",
		"Authorization: Bearer abcdefghijklmnopqrstuvwxyz",
		"AKIAABCDEFGHIJKLMNOP",
	} {
		if out := RedactSecrets(in); !strings.Contains(out, "[REDACTED]") {
			t.Errorf("not redacted: %q -> %q", in, out)
		}
	}
}

func TestTurnKeyDedupes(t *testing.T) {
	a := QARecord{Q: "hi  there", A: "ok"}
	b := QARecord{Q: "hi there", A: "ok", Folder: "/elsewhere"}
	if turnKey(a) != turnKey(b) {
		t.Fatal("same turn from two tools must share a key")
	}
}

func TestSearchNeedsWords(t *testing.T) {
	c := &Client{log: newLogger(nil)}
	if _, err := c.search(SearchOptions{}); err == nil {
		t.Fatal("empty query must error")
	}
}
