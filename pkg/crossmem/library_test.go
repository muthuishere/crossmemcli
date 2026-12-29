package crossmem

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muthuishere/crossmemcli/internal/budget"
)

// The library used on its own, as a host application would. Stores are made up
// and the gate is a temporary directory.

func TestOptionsMemoryPercent(t *testing.T) {
	t.Setenv(budget.Env, "")
	root := t.TempDir()
	writeSession(t, root, "s", userLine("needle"), assistantLine("ok"))
	dir := t.TempDir()
	stores := `"stores":{"claude:jsonl-projects":` + strconv.Quote(filepath.Join(root, "claude")) + `}`
	withLimit, without := filepath.Join(dir, "limit.json"), filepath.Join(dir, "plain.json")
	mustWrite(t, withLimit, `{"memory":{"percent":8},`+stores+`}`)
	mustWrite(t, without, `{`+stores+`}`)
	def := budget.Default()

	for _, tc := range []struct {
		name  string
		file  string
		opts  Options
		want  float64
		set   bool
		noted bool
	}{
		{"nothing set", without, Options{}, def, false, false},
		{"option", without, Options{MemoryPercent: 3}, 3, true, false},
		{"file", withLimit, Options{}, 8, true, false},
		{"option lowers the file", withLimit, Options{MemoryPercent: 3}, 3, true, false},
		{"option cannot raise the file", withLimit, Options{MemoryPercent: 15}, 8, true, false},
		{"own config cannot raise the file", withLimit, Options{Config: &Config{Memory: MemoryConfig{Percent: 19}}}, 8, true, false},
		{"own config lowers", withLimit, Options{Config: &Config{Memory: MemoryConfig{Percent: 2}}}, 2, true, false},
		{"too high", without, Options{MemoryPercent: 50}, 20, true, true},
		{"infinite", without, Options{MemoryPercent: math.Inf(1)}, 20, true, true},
		{"too low", without, Options{MemoryPercent: 0.2}, 1, true, true},
		{"NaN", without, Options{MemoryPercent: math.NaN()}, def, false, true},
		{"negative", without, Options{MemoryPercent: -3}, def, false, true},
		{"negative infinity", without, Options{MemoryPercent: math.Inf(-1)}, def, false, true},
	} {
		t.Setenv("CROSSMEM_CONFIG", tc.file)
		opts := tc.opts
		opts.CurrentSessionIDs = []string{}
		c, err := New(opts)
		if err != nil {
			t.Fatal(tc.name, err)
		}
		got := c.MemoryLimit()
		if got.Percent != tc.want || got.Set != tc.set || (got.Note != "") != tc.noted {
			t.Errorf("%s: %+v, want percent %g set %v noted %v", tc.name, got, tc.want, tc.set, tc.noted)
		}
		if got.Total != budget.Total(got.Percent) || c.HeapLimit() != got.Total/2 {
			t.Errorf("%s: total %d heap %d", tc.name, got.Total, c.HeapLimit())
		}
		// With no Config, the user's stores still come from the file.
		if opts.Config == nil {
			if sessions, err := c.List(context.Background(), ListOptions{}); err != nil || len(sessions) != 1 {
				t.Errorf("%s: sessions %d %v", tc.name, len(sessions), err)
			}
		}
	}
}

// Two clients in one process must exclude each other exactly as two processes
// do, on every OS, and a waiter must stop when its context does.
func TestClientsInOneProcessExcludeEachOther(t *testing.T) {
	t.Setenv(lockDirEnv, t.TempDir())
	root := bigStore(t, 1, 1, 1000)
	holder, waiter := helperClient(root, nil), helperClient(root, nil)
	release, err := holder.heavy()
	if err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func(context.Context) error{
		"List":       func(ctx context.Context) error { _, err := waiter.List(ctx, ListOptions{}); return err },
		"Load":       func(ctx context.Context) error { _, err := waiter.Load(ctx, "devin:x", LoadSummary); return err },
		"Transcript": func(ctx context.Context) error { _, err := waiter.Transcript(ctx, "devin:x"); return err },
		"Search": func(ctx context.Context) error {
			_, err := waiter.Search(ctx, SearchOptions{Query: "needle"})
			return err
		},
		"SearchMany": func(ctx context.Context) error {
			_, err := waiter.SearchMany(ctx, SearchOptions{}, []string{"needle"})
			return err
		},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		if err := call(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s did not wait for the other client: %v", name, err)
		}
		cancel()
	}
	release()
	if _, err := waiter.Search(context.Background(), SearchOptions{Query: "needle"}); err != nil {
		t.Fatal(err)
	}
}

// A gated function that called another gated one would wait for itself for
// ever. Every public one that takes the gate is run once.
func TestNoGatedFunctionWaitsForItself(t *testing.T) {
	t.Setenv(lockDirEnv, t.TempDir())
	root := bigStore(t, 1, 1, 1000)
	config := filepath.Join(t.TempDir(), "config.json")
	writeConfigPointingEveryStoreAt(t, config, map[string]string{"claude:jsonl-projects": filepath.Join(root, "claude")})
	t.Setenv("CROSSMEM_CONFIG", config)
	resetConfigForTest(t)

	c := helperClient(root, nil)
	ctx := context.Background()
	sessions, err := c.List(ctx, ListOptions{})
	if err != nil || len(sessions) != 1 {
		t.Fatal(len(sessions), err)
	}
	ref, out, folder := sessions[0].Ref, t.TempDir(), t.TempDir()
	done := make(chan string)
	go func() {
		defer close(done)
		calls := []func() error{
			func() error { _, err := c.Load(ctx, ref, LoadFull); return err },
			func() error { _, err := c.Transcript(ctx, ref); return err },
			func() error { _, err := c.Search(ctx, SearchOptions{Query: "needle"}); return err },
			func() error { _, err := c.SearchMany(ctx, SearchOptions{}, []string{"needle"}); return err },
			func() error { _, err := SearchSessions(SearchOptions{Query: "needle"}); return err },
			func() error { _, err := SearchSessionsMany(SearchOptions{}, []string{"needle"}); return err },
			func() error { _, err := ListSessions(ListOptions{Questions: true}); return err },
			func() error { _, err := BuildContext(ListOptions{}); return err },
			func() error { _, err := BuildSessionContext(ref, folder, false); return err },
			func() error { _, err := UpdateContext(ListOptions{CWD: folder}); return err },
			func() error { _, err := ExportConversations(ConvExportOptions{Out: out}); return err },
			func() error { _, err := ImportConversations(ConvImportOptions{In: out, Out: t.TempDir()}); return err },
			func() error { _, err := ExportDump(ExportOptions{Out: filepath.Join(out, "dump")}); return err },
			func() error {
				_, err := ImportDump(ImportOptions{In: filepath.Join(out, "dump"), DryRun: true})
				return err
			},
		}
		for i, call := range calls {
			if err := call(); err != nil {
				done <- fmt.Sprintf("call %d: %v", i, err)
			}
		}
	}()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case msg, ok := <-done:
			if !ok {
				return
			}
			t.Error(msg)
		case <-timeout:
			t.Fatal("a gated function is waiting for itself")
		}
	}
}

// manyClients is what one host process does: several clients searching at once.
func manyClients(root string) error {
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := helperClient(root, nil)
			hits, err := c.Search(context.Background(), SearchOptions{Query: "needle"})
			if err == nil && len(hits) != 3 {
				err = fmt.Errorf("%d hits", len(hits))
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func TestClientsAcrossProcessesShareOneGate(t *testing.T) {
	t.Setenv(lockDirEnv, t.TempDir())
	t.Setenv(budget.Env, "64M")
	root := bigStore(t, 3, 12, 250<<10) // small enough for sixteen searches under -race
	release, err := helperClient(root, nil).heavy()
	if err != nil {
		t.Fatal(err)
	}

	var cmds []*exec.Cmd
	var pids []string
	done := make(chan error, 4)
	for range 4 {
		cmd := helper("many", root, "GOMEMLIMIT=32MiB")
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer cmd.Process.Kill()
		cmds, pids = append(cmds, cmd), append(pids, strconv.Itoa(cmd.Process.Pid))
	}
	for _, cmd := range cmds {
		go func() { done <- cmd.Wait() }()
	}
	// Nothing may get through while the gate is held here.
	select {
	case err := <-done:
		t.Fatalf("a process got past a held gate: %v", err)
	case <-time.After(time.Second):
	}
	release()

	peakKB, left := 0, len(cmds)
	timeout := time.After(3 * time.Minute)
	for left > 0 {
		select {
		case err := <-done:
			if left--; err != nil {
				t.Error(err)
			}
		case <-timeout:
			t.Fatal("processes did not finish")
		case <-time.After(20 * time.Millisecond):
			if runtime.GOOS == "windows" {
				continue
			}
			out, _ := exec.Command("ps", "-o", "rss=", "-p", strings.Join(pids, ",")).Output()
			sum := 0
			for _, field := range strings.Fields(string(out)) {
				n, _ := strconv.Atoi(field)
				sum += n
			}
			peakKB = max(peakKB, sum)
		}
	}
	t.Logf("4 processes of 4 clients: peak summed RSS %d MB", peakKB>>10)
	if peakKB > 300<<10 {
		t.Errorf("peak summed RSS %d MB", peakKB>>10)
	}
}
