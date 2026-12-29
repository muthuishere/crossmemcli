package crossmem

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muthuishere/crossmemcli/internal/budget"
)

func TestMemoryPercentIsValidated(t *testing.T) {
	for in, want := range map[string]struct {
		percent float64
		noted   bool
	}{
		`{}`: {0, false}, `{"percent":3}`: {3, false}, `{"percent":90}`: {20, true}, `{"percent":0.2}`: {1, true},
		`{"percent":-1}`: {0, true}, `{"percent":"lots"}`: {0, true}, `7`: {0, true},
	} {
		got := parseMemory(json.RawMessage(in))
		if got.Percent != want.percent || (got.Note != "") != want.noted {
			t.Errorf("%s = %+v", in, got)
		}
	}
	path := filepath.Join(t.TempDir(), "config.json")
	mustWrite(t, path, `{"memory":{"percent":"x"},"dumpDir":"/tmp/d"}`)
	t.Setenv("CROSSMEM_CONFIG", path)
	config, err := LoadConfig()
	if err != nil || config.DumpDir != "/tmp/d" || !strings.Contains(config.Memory.Note, fmt.Sprintf("default %g", budget.Default())) {
		t.Fatalf("a bad limit must not discard the file: %v %+v", err, config)
	}
}

// Copies of one turn can carry different times. Dropping a pruned copy must not
// lose a hit, whatever order they are read in.
func TestCollectorKeepsBestCopyAfterPruning(t *testing.T) {
	col := newCollector(1)
	add := func(k int, time string, order uint64) {
		col.add(candidate{key: turnHash{byte(k), byte(k >> 8), 1}, score: 1, time: time, order: order}, func() Hit { return Hit{Time: time, Score: k} })
	}
	add(0, "2026-03-01", 100)
	for k := 1; k <= 66; k++ {
		add(k, "2026-02-01", uint64(100+k))
	}
	add(0, "2026-01-01", 0)
	if hits := col.hits(); len(hits) != 1 || hits[0].Time != "2026-03-01" {
		t.Fatalf("hits = %+v", hits)
	}
}

func TestSetMemoryPercent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.json")
	t.Setenv("CROSSMEM_CONFIG", path)
	if _, m, err := SetMemoryPercent("8"); err != nil || m.Percent != 8 {
		t.Fatal(m, err)
	}
	mustWrite(t, path, `{"dumpDir":"/tmp/d","memory":{"percent":8}}`)
	if _, m, err := SetMemoryPercent("99"); err != nil || m.Percent != 20 || m.Note == "" {
		t.Fatal(m, err)
	}
	for _, bad := range []string{"lots", "0", "-2", "", "1}"} {
		if _, _, err := SetMemoryPercent(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	config, err := LoadConfig()
	if err != nil || config.Memory.Percent != 20 || config.DumpDir != "/tmp/d" {
		t.Fatalf("%v %+v", err, config)
	}
	mustWrite(t, path, "not json")
	if _, _, err := SetMemoryPercent("5"); err == nil || readFile(t, path) != "not json" {
		t.Fatal("a broken file must be left alone")
	}
}

// The template must leave the percent to the machine.
func TestInitConfigDoesNotPinThePercent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("CROSSMEM_CONFIG", path)
	if _, created, err := InitConfig(); err != nil || !created {
		t.Fatal(created, err)
	}
	config, err := LoadConfig()
	if err != nil || config.Memory.Percent != 0 || config.Memory.Note != "" {
		t.Fatalf("%v %+v", err, config.Memory)
	}
}

func TestABrokenConfigKeepsOrReportsTheMemoryShare(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("CROSSMEM_CONFIG", path)
	t.Cleanup(resetConfig)

	mustWrite(t, path, `{"memory":{"percent":2},"stores":{"bogus":"x"}}`)
	resetConfig()
	if m := defaultClient().config.Memory; m.Percent != 2 {
		t.Fatalf("a bad store key dropped the limit: %+v", m)
	}
	mustWrite(t, path, "not json")
	resetConfig()
	if m := defaultClient().config.Memory; m.Note == "" {
		t.Fatal("an unreadable config says nothing about the limit")
	}
}

func TestProcessesShareTheLowestLimit(t *testing.T) {
	t.Setenv(budget.Env, "")
	dir := t.TempDir()
	t.Setenv(lockDirEnv, dir)
	low, high := budget.Total(1), budget.Total(10)

	// Another process, waiting or running, that is allowed less.
	withdraw := announce(dir, low)
	// And one that was killed: its file is left behind, unlocked.
	stale := filepath.Join(dir, "limits", "p-stale")
	mustWrite(t, stale, "1024")

	c := helperClient(t.TempDir(), nil)
	c.config.Memory.Percent = 10
	release, err := c.heavy()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.plan().Heap; got != low/2 {
		t.Errorf("heap = %d, want half of the lowest total %d", got, low)
	}
	release()
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("a dead process's limit was not removed")
	}

	withdraw()
	release, err = c.heavy()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got := c.plan().Heap; got != high/2 {
		t.Errorf("heap = %d after the low one left, want %d", got, high/2)
	}
}
