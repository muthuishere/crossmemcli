package crossmem

import (
	"os"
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
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
