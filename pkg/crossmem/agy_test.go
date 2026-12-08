package crossmem

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// pbBytes encodes one length-delimited field.
func pbBytes(num int, b []byte) []byte {
	return append(append(pbUvarint(uint64(num<<3|2)), pbUvarint(uint64(len(b)))...), b...)
}

func pbUvarint(v uint64) []byte {
	var out []byte
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

func pbVarint(num int, v uint64) []byte {
	return append(pbUvarint(uint64(num<<3)), pbUvarint(v)...)
}

func TestClientAgyListsAndReadsConversation(t *testing.T) {
	work := filepath.Join(t.TempDir(), "repo")
	dir := filepath.Join(t.TempDir(), "antigravity-cli")
	if err := os.MkdirAll(filepath.Join(dir, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	summary := filepath.Join(dir, "conversation_summaries.db")
	sdb, err := sql.Open("sqlite", summary)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sdb.Exec(`create table conversation_summaries (conversation_id text primary key, title text not null default '', step_count integer not null default 0, last_modified_time datetime not null, workspace_uris text not null, parent_conversation_id text not null default '')`); err != nil {
		t.Fatal(err)
	}
	uri := `["file://` + filepath.ToSlash(work) + `"]`
	for _, r := range [][]string{{"conv-1", "Plan the exporter", "", "2026-12-06 18:36:51.60513+00:00"}, {"conv-sub", "child", "conv-1", "2026-12-06 18:40:00+00:00"}} {
		if _, err := sdb.Exec(`insert into conversation_summaries values (?, ?, 5, ?, ?, ?)`, r[0], r[1], r[3], uri, r[2]); err != nil {
			t.Fatal(err)
		}
	}
	sdb.Close()

	cdb, err := sql.Open("sqlite", filepath.Join(dir, "conversations", "conv-1.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cdb.Exec(`create table steps (idx integer primary key, step_type integer not null, step_payload blob)`); err != nil {
		t.Fatal(err)
	}
	ts := pbBytes(5, pbBytes(1, pbVarint(1, 1796573249)))
	user := append(append([]byte{}, ts...), pbBytes(19, append(pbBytes(2, []byte("build the exporter")), pbBytes(3, []byte("dup"))...))...)
	toolOnly := append(append([]byte{}, ts...), pbBytes(20, pbBytes(7, []byte("call")))...)
	reply := append(append([]byte{}, ts...), pbBytes(20, pbBytes(1, []byte("built it")))...)
	for i, step := range []struct {
		kind int
		b    []byte
	}{{14, user}, {15, toolOnly}, {132, []byte("tool output")}, {15, reply}} {
		if _, err := cdb.Exec(`insert into steps values (?, ?, ?)`, i, step.kind, step.b); err != nil {
			t.Fatal(err)
		}
	}
	cdb.Close()

	c := newTestClient(t, map[string]string{"agy:sqlite-sessions": summary})
	ctx := context.Background()
	sessions, err := c.List(ctx, ListOptions{CWD: work, Provider: "agy", Limit: 5, Questions: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Ref != "agy:conv-1" || sessions[0].Title != "Plan the exporter" || sessions[0].Workspace != work {
		t.Fatalf("sessions = %+v, want only the parent conversation", sessions)
	}
	if sessions[0].FirstQuestion != "build the exporter" {
		t.Fatalf("first question = %q", sessions[0].FirstQuestion)
	}
	tr, err := c.Transcript(ctx, "agy:conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Events) != 2 || tr.Events[0].Role != "user" || tr.Events[0].Content != "build the exporter" || tr.Events[1].Role != "assistant" || tr.Events[1].Content != "built it" {
		t.Fatalf("transcript = %+v", tr)
	}
	if got := c.agyConversationDB("../conv-1"); got != "" {
		t.Fatalf("path-traversal id resolved to %q", got)
	}
}
