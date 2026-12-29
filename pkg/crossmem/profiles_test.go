package crossmem

import (
	"os"
	"path/filepath"
	"testing"
)

func mk(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestInitFindsProfilesAndIsIdempotent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("KARYA_HOME", "")
	t.Setenv("CROSSMEM_CONFIG", filepath.Join(home, "cfg", "config.json"))
	ResetConfig()
	t.Cleanup(ResetConfig)

	mk(t, filepath.Join(home, ".claude", "projects"))      // built-in default
	mk(t, filepath.Join(home, ".claude-work", "projects")) // second profile
	mk(t, filepath.Join(home, ".claude-notes"))            // no projects: not a profile
	mk(t, filepath.Join(home, ".codex-alt", "sessions"))
	mk(t, filepath.Join(home, ".karya", "projects"))
	if err := os.Symlink(filepath.Join(home, ".claude-work", "projects"), filepath.Join(home, ".claude-link-projects")); err != nil {
		t.Fatal(err)
	}
	mk(t, filepath.Join(home, ".claude-link"))
	if err := os.Symlink(filepath.Join(home, ".claude-work", "projects"), filepath.Join(home, ".claude-link", "projects")); err != nil {
		t.Fatal(err)
	}

	res, err := InitProfiles(InitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, p := range res.Added {
		got[p.Key+" "+p.Path] = true
	}
	for _, want := range []string{
		"claude:jsonl-projects ~/.claude-work/projects",
		"codex:jsonl-sessions ~/.codex-alt/sessions",
	} {
		if !got[want] {
			t.Errorf("missing %q in %v", want, got)
		}
	}
	if len(res.Added) != 2 {
		t.Errorf("want 2 added (built-in .claude/.karya and the symlink alias are not new), got %v", res.Added)
	}
	if !res.Wrote {
		t.Error("expected the config to be written")
	}

	again, err := InitProfiles(InitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Added) != 0 || again.Wrote {
		t.Errorf("second run must change nothing: %+v", again)
	}
	// Registered profiles are now read by list.
	c := defaultClient()
	roots := c.storePaths("claude", "jsonl-projects")
	found := false
	for _, r := range roots {
		if filepath.Base(filepath.Dir(r)) == ".claude-work" {
			found = true
		}
	}
	if !found {
		t.Errorf("the registered profile is not a store root: %v", roots)
	}
}

func TestInitAddRejectsUnknownKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CROSSMEM_CONFIG", filepath.Join(home, "config.json"))
	ResetConfig()
	t.Cleanup(ResetConfig)
	if _, err := InitProfiles(InitOptions{Add: map[string][]string{"nope": {"/x"}}}); err == nil {
		t.Fatal("unknown key must error")
	}
}
