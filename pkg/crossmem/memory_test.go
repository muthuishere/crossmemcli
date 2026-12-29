package crossmem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muthuishere/crossmemcli/internal/budget"
)

// All text in these fixtures is made up.

const (
	helperEnv     = "CROSSMEM_TEST_HELPER"
	helperRootEnv = "CROSSMEM_TEST_ROOT"
)

func helperClient(root string, notice io.Writer) *Client {
	stores := map[string][]string{}
	for _, key := range StoreKeys() {
		stores[key] = []string{filepath.Join(root, "nowhere")}
	}
	stores["claude:jsonl-projects"] = []string{filepath.Join(root, "claude")}
	stores["opencode:sqlite-sessions"] = []string{filepath.Join(root, "opencode.db")}
	c, err := New(Options{Config: &Config{Stores: stores}, CurrentSessionIDs: []string{}, Notice: notice})
	if err != nil {
		panic(err)
	}
	return c
}

func runHelper(mode string) {
	c := helperClient(os.Getenv(helperRootEnv), os.Stderr)
	switch mode {
	case "hold":
		if _, err := c.heavy(); err != nil {
			panic(err)
		}
		fmt.Println("held")
		time.Sleep(time.Minute)
	case "many":
		if err := manyClients(os.Getenv(helperRootEnv)); err != nil {
			panic(err)
		}
	case "search":
		hits, err := c.Search(context.Background(), SearchOptions{Query: "needle", Limit: 100})
		if err != nil {
			panic(err)
		}
		_ = json.NewEncoder(os.Stdout).Encode(hits)
	}
	os.Exit(0)
}

func helper(mode, root string, env ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(append(os.Environ(), helperEnv+"="+mode, helperRootEnv+"="+root), env...)
	return cmd
}

func userLine(text string) string {
	return fmt.Sprintf(`{"type":"user","timestamp":"2026-09-12T09:00:00Z","message":{"content":%q}}`, text)
}

func assistantLine(text string) string {
	return fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":%q}]}}`, text)
}

func toolLine(n int) string {
	return fmt.Sprintf(`{"type":"user","timestamp":"2026-09-11T08:00:00Z","toolUseResult":"ok","message":{"content":[{"type":"tool_result","content":"%s"}]}}`, strings.Repeat("needle-in-tool-output ", n/22))
}

func writeSession(t *testing.T, root, name string, lines ...string) string {
	t.Helper()
	path := filepath.Join(root, "claude", "-tmp-repo", name+".jsonl")
	mustWrite(t, path, strings.Join(lines, "\n")+"\n")
	return path
}

// bigStore writes sessions that are nearly all tool output.
func bigStore(t *testing.T, sessions, toolLines, lineBytes int) string {
	t.Helper()
	root := t.TempDir()
	for s := range sessions {
		lines := []string{userLine(fmt.Sprintf("question %d about the needle", s))}
		for range toolLines {
			lines = append(lines, toolLine(lineBytes))
		}
		writeSession(t, root, fmt.Sprintf("s%02d", s), append(lines, assistantLine(fmt.Sprintf("answer %d", s)))...)
	}
	return root
}

func TestEachLineBoundsLongLines(t *testing.T) {
	const max = 100 << 10
	exact := strings.Repeat("x", max)
	in := "first\n" + strings.Repeat("y", max+1) + "\n\n" + exact + "\n" + strings.Repeat("z", 3<<20) + "\nlast"
	var got []string
	skipped, err := eachLine(strings.NewReader(in), max, func(l []byte) { got = append(got, string(l)) })
	if err != nil || skipped != 2 || !reflect.DeepEqual(got, []string{"first", exact, "last"}) {
		t.Fatalf("skipped=%d err=%v lines=%d", skipped, err, len(got))
	}
}

func TestVeryLongLineIsSkippedAndReported(t *testing.T) {
	t.Setenv(budget.Env, "64M") // a 1 MiB line limit
	root := t.TempDir()
	writeSession(t, root, "s", userLine("before the needle"), assistantLine(strings.Repeat("huge needle ", 400000)), assistantLine("after it"))
	var notes bytes.Buffer
	hits, err := helperClient(root, &notes).Search(context.Background(), SearchOptions{Query: "needle"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("err=%v hits=%+v", err, hits)
	}
	if !strings.Contains(notes.String(), "skipped 1 transcript lines longer than") {
		t.Fatalf("no note about the skipped line: %q", notes.String())
	}
}

// wholeFilePairs is how turns were read before streaming: the whole file, then
// every event. It is the reference the streaming reader must agree with.
func wholeFilePairs(t *testing.T, c *Client, s Session) []QARecord {
	t.Helper()
	data, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	var events []event
	for _, line := range bytes.Split(data, []byte("\n")) {
		if line = bytes.TrimSpace(line); len(line) > 0 {
			events = append(events, eventsFromLine(line, s.Provider)...)
		}
	}
	return qaPairs(events, s)
}

func TestSearchMatchesWholeFileReference(t *testing.T) {
	root := t.TempDir()
	// Starts with tool output: the question-less turn takes its time.
	writeSession(t, root, "tool-first", toolLine(2000), assistantLine("needle before any question"), userLine("needle one"), toolLine(100), assistantLine("part one"), assistantLine("part two needle"))
	writeSession(t, root, "plain", userLine("unrelated"), assistantLine("nothing"), userLine("Needle NEEDLE"), assistantLine("yes"))
	writeSession(t, root, "copy", userLine("needle one"), assistantLine("part one"), assistantLine("part two needle"))
	for i := range 300 {
		writeSession(t, root, fmt.Sprintf("many%03d", i), userLine(fmt.Sprintf("needle %d %s", i, strings.Repeat("needle ", i%7))), assistantLine("ok"))
	}
	c := helperClient(root, nil)
	sessions, err := c.listSessions(ListOptions{Limit: allSessionsLimit})
	if err != nil {
		t.Fatal(err)
	}
	// The reference: rank every match, then keep the first copy of each turn.
	var all []Hit
	var keys []turnHash
	for _, s := range sessions {
		old := wholeFilePairs(t, c, s)
		var lite []QARecord
		c.eachQA(s, turnLite, c.plan(), &readStats{}, func(qa QARecord) { lite = append(lite, qa) })
		var full []QARecord
		c.eachQA(s, turnFull, c.plan(), &readStats{}, func(qa QARecord) { full = append(full, qa) })
		if !reflect.DeepEqual(full, old) {
			t.Fatalf("%s: full turns differ", s.Path)
		}
		for i := range old {
			old[i].Messages = nil
		}
		if !reflect.DeepEqual(lite, old) {
			t.Fatalf("%s: lite turns differ\n%+v\n%+v", s.Path, lite, old)
		}
		for _, qa := range old {
			hit, ok := matchTurn(qa, []string{"needle"})
			if !ok {
				continue
			}
			hit.Provider, hit.Ref, hit.SessionID = s.Provider, s.Ref, s.ID
			all, keys = append(all, hit), append(keys, turnKey(qa))
		}
	}
	order := make([]int, len(all))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := all[order[i]], all[order[j]]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return a.Time > b.Time
	})
	seen := map[turnHash]bool{}
	var want []Hit
	for _, i := range order {
		if !seen[keys[i]] {
			seen[keys[i]] = true
			want = append(want, all[i])
		}
	}
	for _, limit := range []int{1, 20, 1000} {
		got, err := c.Search(context.Background(), SearchOptions{Query: "needle", Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want[:min(limit, len(want))]) {
			t.Fatalf("limit %d: hits differ from the reference (%d vs %d)", limit, len(got), len(want))
		}
	}
	many, err := c.SearchMany(context.Background(), SearchOptions{Limit: 1000}, []string{"needle", "part two"})
	if err != nil {
		t.Fatal(err)
	}
	one, _ := c.Search(context.Background(), SearchOptions{Query: "part two", Limit: 1000})
	if !reflect.DeepEqual(many[0].Hits, want) || !reflect.DeepEqual(many[1].Hits, one) {
		t.Fatal("a multi-query run differs from single queries")
	}
}

func TestPreviewRingMatchesFitPreview(t *testing.T) {
	for _, maxChars := range []int{10, 200, 900} {
		for _, lengths := range [][]int{{}, {5}, {5000}, {5000, 1, 3000}, {0, 700, 0, 0, 9, 4000, 2, 8, 0, 6000}, {1, 2, 3, 4, 5, 6, 7, 8, 9}, {4000, 0, 0, 0, 0, 0, 0, 0, 0, 7}} {
			for _, window := range []int{3, 8, 100} {
				ring := newPreviewRing(window, maxChars)
				var all []string
				for i, n := range lengths {
					line := strings.Repeat(string(rune('a'+i)), n)
					ring.add(line)
					all = append(all, line)
				}
				var chunks []string
				for _, line := range all[max(0, len(all)-window):] {
					if line != "" {
						chunks = append(chunks, line)
					}
				}
				if got, want := ring.preview("\n\n"), fitPreview(chunks, "\n\n", maxChars); got != want {
					t.Fatalf("max=%d window=%d lengths=%v\n got %q\nwant %q", maxChars, window, lengths, got, want)
				}
			}
		}
	}
}

// peakHeap runs fn and returns the most the Go heap held meanwhile.
func peakHeap(fn func()) uint64 {
	var stats runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&stats)
	base, peak := stats.HeapAlloc, stats.HeapAlloc
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				var s runtime.MemStats
				runtime.ReadMemStats(&s)
				peak = max(peak, s.HeapAlloc)
			}
		}
	}()
	fn()
	close(stop)
	<-done
	return peak - base
}

func TestLargeTranscriptsStayInBudget(t *testing.T) {
	t.Setenv(budget.Env, "64M")
	root := bigStore(t, 4, 200, 250<<10) // 4 x 50 MB
	c := helperClient(root, nil)
	for name, run := range map[string]func() error{
		"search": func() error {
			hits, err := c.Search(context.Background(), SearchOptions{Query: "needle"})
			if err == nil && len(hits) != 4 {
				err = fmt.Errorf("hits = %d", len(hits))
			}
			return err
		},
		"load": func() error {
			sessions, err := c.List(context.Background(), ListOptions{})
			if err == nil {
				_, err = c.Load(context.Background(), sessions[0].Ref, LoadFull)
			}
			return err
		},
		"export": func() error {
			_, err := c.with(context.Background()).exportConversations(ConvExportOptions{Out: t.TempDir(), Format: ExportFormatChat})
			return err
		},
	} {
		var err error
		peak := peakHeap(func() { err = run() })
		t.Logf("%s peak heap %d MiB", name, peak>>20)
		if err != nil || peak > 48<<20 {
			t.Errorf("%s: err=%v peak heap %d MiB over a 200 MB store", name, err, peak>>20)
		}
	}
}

func TestGateIsReleasedWhenTheHolderIsKilled(t *testing.T) {
	t.Setenv(lockDirEnv, t.TempDir())
	root := t.TempDir()
	cmd := helper("hold", root)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	if _, err := io.ReadFull(out, make([]byte, 4)); err != nil {
		t.Fatal(err)
	}

	var notes bytes.Buffer
	c := helperClient(root, &notes)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := c.List(ctx, ListOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a waiter must wait, and give up when canceled: %v", err)
	}
	if !strings.Contains(notes.String(), "waiting for it to finish") {
		t.Fatalf("no waiting note: %q", notes.String())
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.List(ctx, ListOptions{}); err != nil {
		t.Fatalf("the gate stayed shut after its holder was killed: %v", err)
	}
}

func TestTwentyProcessesStayInBudget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("measures with ps")
	}
	root := bigStore(t, 3, 40, 250<<10)
	var (
		cmds     []*exec.Cmd
		outs     [20]bytes.Buffer
		notes    [20]bytes.Buffer
		wg       sync.WaitGroup
		done     = make(chan struct{})
		pids     []string
		failures = make(chan error, 20)
	)
	for i := range 20 {
		cmd := helper("search", root, budget.Env+"=64M", "GOMEMLIMIT=32MiB")
		cmd.Stdout, cmd.Stderr = &outs[i], &notes[i]
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds, pids = append(cmds, cmd), append(pids, strconv.Itoa(cmd.Process.Pid))
	}
	for _, cmd := range cmds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := cmd.Wait(); err != nil {
				failures <- err
			}
		}()
	}
	go func() { wg.Wait(); close(done) }()
	peakKB := 0
	for running := true; running; {
		select {
		case <-done:
			running = false
		case <-time.After(20 * time.Millisecond):
			out, _ := exec.Command("ps", "-o", "rss=", "-p", strings.Join(pids, ",")).Output()
			sum := 0
			for _, field := range strings.Fields(string(out)) {
				n, _ := strconv.Atoi(field)
				sum += n
			}
			peakKB = max(peakKB, sum)
		}
	}
	close(failures)
	for err := range failures {
		t.Errorf("a search failed: %v", err)
	}
	waited := 0
	for i := range 20 {
		if outs[i].String() != outs[0].String() || !strings.Contains(outs[i].String(), "question 2") {
			t.Fatalf("process %d returned different hits", i)
		}
		if strings.Contains(notes[i].String(), "waiting") {
			waited++
		}
	}
	// 20 idle waiters plus one worker: each process is mostly the Go runtime.
	t.Logf("20 processes: peak summed RSS %d MB, %d waited", peakKB>>10, waited)
	if peakKB > 700<<10 {
		t.Errorf("peak summed RSS %d MB", peakKB>>10)
	}
	if waited < 10 {
		t.Errorf("only %d of 20 waited: the gate is not serialising them", waited)
	}
}
