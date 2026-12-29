//go:build unix

package crossmem

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// One huge OpenCode message row is joined to every one of its parts. SQLite's
// memory is outside the Go heap, so this measures a whole child process.
func TestHugeOpenCodeMessageIsNotCopiedPerPart(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "opencode.db")
	mustWriteOpenCodeDB(t, path, false, []ocSession{{id: "s1", directory: "/tmp/repo", title: "t", updated: 1}})
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`delete from part`)
	exec(`delete from message`)
	big := fmt.Sprintf(`{"role":"user","summary":%q}`, strings.Repeat("made up ", 1<<19)) // 4 MiB
	exec(`insert into message (id, session_id, time_created, data) values ('m1','s1',1,?)`, big)
	for i := range 200 {
		exec(`insert into part (id, message_id, session_id, time_created, data) values (?,'m1','s1',?,?)`,
			fmt.Sprintf("p%03d", i), i, fmt.Sprintf(`{"type":"text","text":"needle %d"}`, i))
	}

	cmd := helper("search", root, "CROSSMEM_MEMORY_BUDGET=64M")
	out, err := cmd.Output()
	if err != nil || !strings.Contains(string(out), "needle") {
		t.Fatalf("err=%v out=%.200s", err, out)
	}
	peak := cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss
	if runtime.GOOS != "darwin" {
		peak <<= 10
	}
	t.Logf("peak RSS %d MB", peak>>20)
	if peak > 300<<20 {
		t.Errorf("peak RSS %d MB: the message row is being copied per part", peak>>20)
	}
}
