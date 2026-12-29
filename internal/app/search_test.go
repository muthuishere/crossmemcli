package app

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/muthuishere/crossmemcli/pkg/crossmem"
)

func TestSearchOneAndSeveralQueries(t *testing.T) {
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, "claude-projects")
	mustWriteCLI(t, filepath.Join(claudeDir, "-tmp-repo", "s.jsonl"),
		`{"type":"user","timestamp":"2026-09-12T09:00:00Z","message":{"content":"how about apples"}}`+"\n"+
			`{"type":"assistant","message":{"content":"apples are fine"}}`+"\n"+
			`{"type":"user","timestamp":"2026-09-12T09:01:00Z","message":{"content":"and pears"}}`+"\n"+
			`{"type":"assistant","message":{"content":"pears too"}}`+"\n")
	configPath := filepath.Join(dir, "config.json")
	writeCLIStoreConfig(t, configPath, map[string]string{"claude:jsonl-projects": claudeDir})
	t.Setenv("CROSSMEM_CONFIG", configPath)
	crossmem.ResetConfig()
	t.Cleanup(crossmem.ResetConfig)

	run := func(args ...string) []byte {
		t.Helper()
		var stdout, stderr bytes.Buffer
		args = append([]string{"search", "--global", "--provider", "claude", "--include-current", "--json"}, args...)
		if err := Run(args, &stdout, &stderr); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return stdout.Bytes()
	}
	var single []crossmem.Hit
	if err := json.Unmarshal(run("apples"), &single); err != nil || len(single) != 1 {
		t.Fatalf("one query must stay a plain array of hits: %v %+v", err, single)
	}
	var many []crossmem.QueryHits
	if err := json.Unmarshal(run("--query", "apples", "--query", "pears too", "--query", "kiwi"), &many); err != nil {
		t.Fatal(err)
	}
	if len(many) != 3 || many[0].Query != "apples" || len(many[0].Hits) != 1 || many[0].Hits[0] != single[0] ||
		len(many[1].Hits) != 1 || many[2].Hits == nil || len(many[2].Hits) != 0 {
		t.Fatalf("multi query = %+v", many)
	}
}
