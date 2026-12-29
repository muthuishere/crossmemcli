package crossmem

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const planted = "password: plantedvalue12345"

// cacheRig is a Claude store and an OpenCode store with a cache of its own.
type cacheRig struct {
	t                *testing.T
	projects, ocPath string
	c                *Client
}

func newCacheRig(t *testing.T) *cacheRig {
	t.Helper()
	t.Setenv(lockDirEnv, t.TempDir())
	root := t.TempDir()
	r := &cacheRig{t: t, projects: filepath.Join(root, "projects"), ocPath: filepath.Join(root, "oc", "opencode.db")}
	r.write("one", turnLines("one", "how do I prune the orchard", "with the blue shears"))
	r.write("two", turnLines("two", "orchard watering times", "at dawn"))
	r.write("secret", turnLines("secret", "orchard gate "+planted, "noted"))
	mustWriteOpenCodeDB(t, r.ocPath, true, []ocSession{
		{id: "oc1", directory: "/work/sample", title: "a", updated: 1_760_000_000_000, question: "orchard fence height", answer: "two metres"},
	})
	r.age(r.ocPath)
	r.c = r.client(Options{})
	return r
}

func (r *cacheRig) client(opts Options) *Client {
	r.t.Helper()
	opts.Config = storesOnly(r.t, map[string]string{"claude:jsonl-projects": r.projects, "opencode:sqlite-sessions": r.ocPath})
	opts.CurrentSessionIDs = []string{}
	c, err := New(opts)
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

func turnLines(id, q, a string) string {
	line := func(kind, text, at string) string {
		return fmt.Sprintf(`{"type":%q,"sessionId":%q,"cwd":"/work/sample","timestamp":%q,"message":{"role":%q,"content":[{"type":"text","text":%q}]}}`, kind, id, at, kind, text) + "\n"
	}
	return line("user", q, "2026-12-01T10:00:00Z") + line("assistant", a, "2026-12-01T10:00:05Z")
}

func (r *cacheRig) file(name string) string { return filepath.Join(r.projects, "p", name+".jsonl") }

// age dates a file long enough ago for it to be cached.
func (r *cacheRig) age(path string) {
	r.t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		r.t.Fatal(err)
	}
}

func (r *cacheRig) write(name, body string) {
	r.t.Helper()
	mustWrite(r.t, r.file(name), body)
	r.age(r.file(name))
}

func (r *cacheRig) search(c *Client, opts SearchOptions) []Hit {
	r.t.Helper()
	if opts.Query == "" {
		opts.Query = "orchard"
	}
	hits, err := c.Search(context.Background(), opts)
	if err != nil {
		r.t.Fatal(err)
	}
	return hits
}

// same checks that a search through the cache finds exactly what one without it
// finds, and returns those hits as text.
func (r *cacheRig) same(step string) string {
	r.t.Helper()
	want := r.search(r.c, SearchOptions{NoCache: true})
	for _, pass := range []string{"cold", "warm"} {
		if got := r.search(r.c, SearchOptions{}); !reflect.DeepEqual(got, want) {
			r.t.Fatalf("%s, %s: cached search differs\n got %+v\nwant %+v", step, pass, got, want)
		}
	}
	return fmt.Sprintf("%+v", want)
}

func (r *cacheRig) stored() string {
	r.t.Helper()
	var all strings.Builder
	for _, e := range cacheEntries(cacheDir()) {
		data, err := os.ReadFile(e.path)
		if err != nil {
			r.t.Fatal(err)
		}
		all.Write(data)
	}
	return all.String()
}

func TestSearchCacheFollowsTheStores(t *testing.T) {
	r := newCacheRig(t)
	r.same("first")
	if !strings.Contains(r.stored(), "blue shears") || !strings.Contains(r.stored(), "two metres") {
		t.Fatal("expected the sessions to be cached")
	}
	if strings.Contains(r.stored(), "plantedvalue12345") {
		t.Fatal("a secret was written to the cache")
	}

	r.write("one", turnLines("one", "how do I prune the orchard", "with the blue shears")+turnLines("one", "orchard ladder", "in the shed"))
	if got := r.same("appended"); !strings.Contains(got, "ladder") {
		t.Fatalf("appended turn missing: %s", got)
	}

	// The same size and modification time, other words.
	info, err := os.Stat(r.file("two"))
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, r.file("two"), turnLines("two", "orchard watering hours", "at dawn"))
	if err := os.Chtimes(r.file("two"), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		r.write("two", turnLines("two", "orchard watering hours", "at dawn"))
	}
	if got := r.same("rewritten"); !strings.Contains(got, "hours") {
		t.Fatalf("rewrite missed: %s", got)
	}

	r.write("one", turnLines("one", "orchard", "cut short"))
	if got := r.same("truncated"); strings.Contains(got, "ladder") {
		t.Fatalf("truncated turn still found: %s", got)
	}

	before := len(cacheEntries(cacheDir()))
	if err := os.Remove(r.file("two")); err != nil {
		t.Fatal(err)
	}
	// Even a search that does not reach the deleted session drops its text.
	r.search(r.c, SearchOptions{Provider: "opencode"})
	if strings.Contains(r.stored(), "watering") {
		t.Fatal("the deleted session's text is still cached")
	}
	// The sessions it did not search and that are unchanged stay.
	if n := len(cacheEntries(cacheDir())); n != before-1 {
		t.Fatalf("entries = %d, want %d", n, before-1)
	}
	if got := r.same("deleted"); strings.Contains(got, "hours") {
		t.Fatalf("deleted session still found: %s", got)
	}
}

func TestSearchCacheSeesUncheckpointedWAL(t *testing.T) {
	r := newCacheRig(t)
	db, err := sql.Open("sqlite", r.ocPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`pragma journal_mode=wal`)
	exec(`pragma wal_autocheckpoint=0`)
	// A first write makes the log; then date both as old, so that the session
	// is cached and there is an entry to reject.
	exec(`update session set title = 'b'`)
	r.age(r.ocPath)
	r.age(r.ocPath + "-wal")
	r.same("before")
	if !strings.Contains(r.stored(), "fence height") {
		t.Fatal("the database session was not cached before the write")
	}
	size := func() int64 {
		info, err := os.Stat(r.ocPath)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	main := size()
	exec(`update part set data = '{"type":"text","text":"orchard fence painted"}' where id = 'oc1-m0-p'`)
	if size() != main {
		t.Fatal("the write was checkpointed; the test needs it in the log only")
	}
	if got := r.same("logged write"); !strings.Contains(got, "painted") {
		t.Fatalf("write in the WAL missed: %s", got)
	}
}

// Entries written under one memory budget serve another, when the same text
// would be read under it.
func TestSearchCacheAcrossLimits(t *testing.T) {
	r := newCacheRig(t)
	r.search(r.c, SearchOptions{})
	s := r.c.openCache()
	session := Session{Provider: "claude", ID: "one", Path: r.file("one"), Ref: r.file("one")}
	sessions, err := r.c.listSessions(ListOptions{Limit: allSessionsLimit})
	if err != nil {
		t.Fatal(err)
	}
	for _, listed := range sessions {
		if listed.ID == "one" {
			session = listed
		}
	}
	stamp, _ := s.stamp(session)
	for _, limits := range []struct {
		line, turn int
		hit        bool
	}{{1 << 20, 1 << 20, true}, {64 << 20, 64 << 20, true}, {100, 1 << 20, false}, {1 << 20, 10, false}} {
		if _, _, ok := s.load(s.path(session), stamp, limits.line, limits.turn); ok != limits.hit {
			t.Errorf("line %d, turn %d: hit = %t", limits.line, limits.turn, ok)
		}
	}
}

func TestSearchCacheDamage(t *testing.T) {
	r := newCacheRig(t)
	want := r.same("first")
	damage := map[string]func([]byte) []byte{
		"flipped byte": func(b []byte) []byte { b[len(b)/2] ^= 0xff; return b },
		"cut short":    func(b []byte) []byte { return b[:len(b)/2] },
		"empty":        func([]byte) []byte { return nil },
		"old format":   func(b []byte) []byte { return append([]byte("crossmem-search-0\n"), b...) },
		"garbage":      func([]byte) []byte { return []byte(strings.Repeat("\xff", 200)) },
	}
	for name, hurt := range damage {
		for _, e := range cacheEntries(cacheDir()) {
			data, err := os.ReadFile(e.path)
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, e.path, string(hurt(data)))
		}
		// What a killed run leaves behind.
		leftover := filepath.Join(cacheDir(), "claude", "dead.tmp")
		mustWrite(t, leftover, "half")
		if got := r.same(name); got != want {
			t.Fatalf("%s: %s", name, got)
		}
		if _, err := os.Stat(leftover); !os.IsNotExist(err) {
			t.Fatalf("%s: temp file left behind", name)
		}
		if !strings.Contains(r.stored(), "blue shears") {
			t.Fatalf("%s: entries not rebuilt", name)
		}
	}
}

func TestSearchCacheIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix modes")
	}
	r := newCacheRig(t)
	r.search(r.c, SearchOptions{})
	err := filepath.Walk(cacheDir(), func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		want := os.FileMode(0o600)
		if info.IsDir() {
			want = 0o700
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s: mode %v, want %v", info.Name(), info.Mode().Perm(), want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSearchCacheOffAndClear(t *testing.T) {
	r := newCacheRig(t)
	r.search(r.client(Options{NoCache: true}), SearchOptions{})
	r.search(r.c, SearchOptions{NoCache: true})
	if n := r.c.CacheInfo().Entries; n != 0 {
		t.Fatalf("switched off, yet %d entries", n)
	}
	userConfig(t, `{"cache":{"enabled":false}}`)
	off := r.client(Options{})
	r.search(off, SearchOptions{})
	if info := off.CacheInfo(); info.Enabled || info.Entries != 0 {
		t.Fatalf("the user's file did not switch it off: %+v", info)
	}
	userConfig(t, `{}`)
	r.search(r.c, SearchOptions{})
	info := r.c.CacheInfo()
	if !info.Enabled || info.Entries == 0 || info.Bytes == 0 || info.MaxBytes != 1024<<20 {
		t.Fatalf("info = %+v", info)
	}
	if err := r.c.ClearCache(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := r.c.CacheInfo().Entries; n != 0 {
		t.Fatalf("%d entries after clearing", n)
	}
}

// userConfig stands in for the file of the person running the command.
func userConfig(t *testing.T, body string) string {
	t.Helper()
	path := writeConfig(t, body)
	t.Setenv("CROSSMEM_CONFIG", path)
	return path
}

func TestSetCache(t *testing.T) {
	path := userConfig(t, `{"dumpDir":"/tmp/kept","cache":{"maxMB":64}}`)
	if _, _, err := SetCache("enabled", "false"); err != nil {
		t.Fatal(err)
	}
	if _, stored, err := SetCache("maxMB", "1"); err != nil || stored.MaxMB != minCacheMB || stored.Note == "" {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	config, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.Cache.on() || config.Cache.MaxMB != minCacheMB || config.DumpDir != "/tmp/kept" {
		t.Fatalf("%s: %+v", path, config)
	}
	for _, bad := range [][2]string{{"enabled", "maybe"}, {"maxMB", "-3"}, {"size", "1"}} {
		if _, _, err := SetCache(bad[0], bad[1]); err == nil {
			t.Fatalf("SetCache(%q, %q) accepted", bad[0], bad[1])
		}
	}
	if parseCache([]byte(`{"enabled":"no"}`)).on() {
		t.Fatal("an unreadable block must leave the cache off")
	}
}

func TestSearchCacheStaysWithinSize(t *testing.T) {
	r := newCacheRig(t)
	for i := range 8 {
		r.write(fmt.Sprintf("big%d", i), turnLines("b", fmt.Sprintf("orchard %d", i), strings.Repeat("leaf ", 2000)))
	}
	r.search(r.c, SearchOptions{Limit: 50})
	s := r.c.openCache()
	s.max = 25_000
	s.finish(nil)
	var total int64
	for _, e := range cacheEntries(cacheDir()) {
		total += e.size
	}
	if total == 0 || total > s.max {
		t.Fatalf("cache is %d bytes, limit %d", total, s.max)
	}
	want := r.search(r.c, SearchOptions{Limit: 50, NoCache: true})
	if got := r.search(r.c, SearchOptions{Limit: 50}); !reflect.DeepEqual(got, want) {
		t.Fatal("hits changed after pruning")
	}
}

func TestCanceledSearchStoresNoPartialSession(t *testing.T) {
	r := newCacheRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	c := r.c.with(ctx)
	s := c.openCache()
	session := Session{Provider: "claude", ID: "one", Path: r.file("one")}
	plan, st := c.plan(), &readStats{}
	s.eachQA(session, plan.MaxLine, plan.MaxTurn, st, func(st *readStats, emit func(QARecord)) {
		cancel()
		emit(QARecord{Q: "half", A: "read"})
	}, func(QARecord) {})
	if n := len(cacheEntries(cacheDir())); n != 0 {
		t.Fatalf("%d entries stored from a canceled read", n)
	}
}

func TestSearchCacheConcurrent(t *testing.T) {
	r := newCacheRig(t)
	want := r.search(r.c, SearchOptions{NoCache: true})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := r.c.Search(context.Background(), SearchOptions{Query: "orchard"})
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("concurrent search differs: %v %+v", err, got)
			}
		}()
	}
	wg.Wait()
}

func TestSearchCacheIsNotExported(t *testing.T) {
	r := newCacheRig(t)
	r.search(r.c, SearchOptions{})
	if !isSearchCache(cacheDir()) {
		t.Fatal("the cache folder must be recognised")
	}
	out := filepath.Join(t.TempDir(), "out")
	// Even a store configured around it does not take it along.
	if _, _, err := r.c.copyStoreDir(filepath.Dir(cacheDir()), out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "search")); !os.IsNotExist(err) {
		t.Fatal("the cache was copied")
	}
}

// The quick test before the patterns must never pass over a secret.
func TestHasSecretAgreesWithRedaction(t *testing.T) {
	long := strings.Repeat("a1B2", 12)
	for _, text := range []string{
		"", "plain words about a key and a monkey", "sk-" + long, "ghp_" + long, "gho_" + long, "github_pat_" + long,
		"AKIA" + strings.Repeat("A", 16), "AIza" + long, "xoxb-" + long, "eyJ" + long + "." + long + "." + long,
		"Bearer " + long, "BEARER " + long, "API_KEY=" + long, "ApiKey: " + long, "my_Secret = " + long, "TOKEN=" + long,
		"passwd: " + long, "PassWord=" + long, "pwd=" + long, "credential = " + long, "ſecret=" + long, "to\u212Aen=" + long,
		"-----BEGIN RSA PRIVATE KEY-----\nabc", planted,
	} {
		if got, want := hasSecret(text), RedactSecrets(text) != text; got != want {
			t.Errorf("hasSecret(%.30q) = %t, redaction says %t", text, got, want)
		}
	}
}
