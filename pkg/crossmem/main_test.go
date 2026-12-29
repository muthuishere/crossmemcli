package crossmem

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain keeps the tests' gate away from the one real crossmem commands use.
func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		runHelper(mode) // a child process of one of the tests
		return
	}
	dir, err := os.MkdirTemp("", "crossmem-lock")
	if err != nil {
		panic(err)
	}
	os.Setenv(lockDirEnv, dir)
	// No test may read the sessions of whoever runs it: every store resolves
	// from an empty home, whatever the caller's environment points at.
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		panic(err)
	}
	for _, name := range []string{
		"CLAUDE_CONFIG_DIR", "CODEX_HOME", "DEVIN_HOME", "DEVIN_DB_PATH", "KARYA_HOME",
		"XDG_CONFIG_HOME", "XDG_DATA_HOME", "CROSSMEM_CONFIG",
	} {
		os.Unsetenv(name)
	}
	for _, name := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA"} {
		os.Setenv(name, home)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
