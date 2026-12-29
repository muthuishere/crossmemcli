package app

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestCacheCommand(t *testing.T) {
	t.Setenv("CROSSMEM_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("CROSSMEM_LOCK_DIR", t.TempDir())
	run := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if err := Run(args, &stdout, &stderr); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return stdout.String()
	}
	if out := run("config", "set", "cache.maxMB", "64"); !strings.Contains(out, "cache.maxMB = 64") {
		t.Fatal(out)
	}
	if out := run("config", "set", "cache.enabled", "false"); !strings.Contains(out, "cache.enabled = false") {
		t.Fatal(out)
	}
	if out := run("cache", "clear"); !strings.Contains(out, "cleared") {
		t.Fatal(out)
	}
	if out := run("cache", "--json"); !strings.Contains(out, `"entries": 0`) {
		t.Fatal(out)
	}
}
