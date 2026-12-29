package crossmem

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/muthuishere/crossmemcli/internal/version"
)

// The search cache keeps each session's questions and answers, so a later
// search reads them instead of the transcript (ADR 5). It never changes what a
// search returns: an entry is used only while every file it was read from is as
// it was, and anything doubtful is read from the source again.
//
// Sessions in which RedactSecrets would hide something are not cached, so a
// detected secret is never written. Entries are private (0700/0600).
const (
	cacheMagic = "crossmem-search-1\n"
	// maxEntry is the most text one session may hold and still be cached; it
	// bounds what reading an entry costs.
	maxEntry = 32 << 20
	// settle is how old a source file must be before its text is cached: two
	// writes this close together could leave the same size and time.
	settle = 2 * time.Second

	entryDirty = 1 // holds a secret: read the source every time

	sweepAlways = 500
	sweepEvery  = time.Hour
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// CacheInfo describes the search cache.
type CacheInfo struct {
	Dir      string `json:"dir"`
	Enabled  bool   `json:"enabled"`
	Entries  int    `json:"entries"`
	Bytes    int64  `json:"bytes"`
	MaxBytes int64  `json:"maxBytes"`
	Note     string `json:"note,omitempty"`
}

// cacheDir is where entries live, beside the lock; empty when there is no
// private place for them.
func cacheDir() string {
	if os.Getenv(lockDirEnv) == "" {
		if _, err := os.UserCacheDir(); err != nil {
			return ""
		}
	}
	return filepath.Join(lockDir(), "search")
}

// CacheInfo reports where the search cache is and how large it is.
func (c *Client) CacheInfo() CacheInfo {
	info := CacheInfo{Dir: cacheDir(), Enabled: c.config.Cache.on(), MaxBytes: c.config.Cache.maxBytes(), Note: c.config.Cache.Note}
	for _, e := range cacheEntries(info.Dir) {
		info.Entries++
		info.Bytes += e.size
	}
	return info
}

// ClearCache deletes the search cache. It waits for running commands first.
func (c *Client) ClearCache(ctx context.Context) error {
	cc := c.with(ctx)
	_, err := gated(cc, func() (struct{}, error) {
		dir := cacheDir()
		if dir == "" {
			return struct{}{}, nil
		}
		return struct{}{}, os.RemoveAll(dir)
	})
	return err
}

// isSearchCache reports whether path is the search cache, which never leaves
// the machine in a dump even if a store is configured around it.
func isSearchCache(path string) bool {
	dir := cacheDir()
	return dir != "" && filepath.Base(path) == filepath.Base(dir) && samePath(path, dir)
}

// SearchCacheInfo is Client.CacheInfo on the default client.
func SearchCacheInfo() CacheInfo { return defaultClient().CacheInfo() }

// ClearSearchCache is Client.ClearCache on the default client.
func ClearSearchCache() error { return defaultClient().ClearCache(context.Background()) }

type cacheEntry struct {
	path string
	size int64
	mod  time.Time
}

func cacheEntries(dir string) []cacheEntry {
	var out []cacheEntry
	if dir == "" {
		return nil
	}
	providers, _ := os.ReadDir(dir)
	for _, p := range providers {
		if !p.IsDir() {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(dir, p.Name()))
		for _, f := range files {
			info, err := f.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			path := filepath.Join(dir, p.Name(), f.Name())
			out = append(out, cacheEntry{path, info.Size(), info.ModTime()})
		}
	}
	return out
}

// searchCache is the cache during one search.
type searchCache struct {
	c     *Client
	dir   string
	build string // the running program: another one may extract differently
	max   int64
	// floor is the age below which sessions are not cached, once the cache has
	// had to drop some to stay within max.
	floor int64

	size                          atomic.Int64
	hits, misses, withheld, wrote atomic.Int64
}

// openCache returns nil when the cache is off or cannot be kept private.
func (c *Client) openCache() *searchCache {
	dir := cacheDir()
	if dir == "" || !c.config.Cache.on() {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	info, err := os.Stat(exe)
	if err != nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		c.log.debugf("cache unavailable err=%q", err)
		return nil
	}
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() || os.Chmod(dir, 0o700) != nil {
		return nil
	}
	s := &searchCache{
		c: c, dir: dir, max: c.config.Cache.maxBytes(),
		build: fmt.Sprintf("%s %s %d %d", version.Version, version.Commit, info.Size(), info.ModTime().UnixNano()),
	}
	for _, e := range cacheEntries(dir) {
		// Left by a killed run. Only the holder of the gate writes.
		if strings.HasSuffix(e.path, ".tmp") {
			_ = os.Remove(e.path)
			continue
		}
		s.size.Add(e.size)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "floor")); err == nil {
		var max, floor int64
		if _, err := fmt.Sscan(string(data), &max, &floor); err == nil && max == s.max && s.size.Load() > s.max/2 {
			s.floor = floor
		}
	}
	return s
}

func (s *searchCache) path(session Session) string {
	sum := sha256.Sum256([]byte(session.Provider + "\x00" + session.ID + "\x00" + session.Path))
	return filepath.Join(s.dir, session.Provider, hex.EncodeToString(sum[:16]))
}

// sources are the files a session's turns are read from. A database is one
// stamp for all its sessions: any write to it, or to its write-ahead log, reads
// them again.
func (c *Client) sources(session Session) []string {
	withLog := func(dbs ...string) []string {
		var files []string
		for _, db := range dbs {
			files = append(files, db, db+"-wal")
		}
		return files
	}
	switch session.Provider {
	case "devin":
		return withLog(c.devinDB())
	case "opencode":
		return withLog(c.openCodeDBs()...)
	case "copilot-cli":
		return withLog(session.Path)
	case "agy":
		return withLog(c.agyConversationDB(session.ID), c.agySummaryDB())
	case "grok":
		return []string{session.Path, filepath.Join(filepath.Dir(session.Path), "rewind_points.jsonl")}
	default:
		return []string{session.Path}
	}
}

// fileState is what a source file must still be for its text to be reused.
func fileState(path string) (string, time.Time) {
	info, err := os.Stat(path)
	if err != nil {
		return "-", time.Time{}
	}
	return fmt.Sprintf("%d %d %s", info.Size(), info.ModTime().UnixNano(), fileIdentity(info)), info.ModTime()
}

// stamp identifies everything a session's turns depend on: the program, what
// the listing said, and each source file. settled is false when a source
// changed too recently to be trusted.
func (s *searchCache) stamp(session Session) (stamp string, settled bool) {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n%d %d %s", s.build, session.Modified.UnixNano(), session.created.UnixNano(), session.Path)
	settled = true
	for _, path := range s.c.sources(session) {
		state, modified := fileState(path)
		fmt.Fprintf(&b, "\n%s\t%s", state, path)
		if !modified.IsZero() && time.Since(modified) < settle {
			settled = false
		}
	}
	return b.String(), settled
}

// stale reports whether an entry's source files are no longer as they were, so
// that it can never be used again: a changed, rewritten or deleted session.
func stale(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return true
	}
	defer file.Close()
	r := bufio.NewReaderSize(file, 1<<10)
	if magic, err := r.Peek(len(cacheMagic)); err != nil || string(magic) != cacheMagic {
		return true
	}
	_, _ = r.Discard(len(cacheMagic))
	n, err := binary.ReadUvarint(r)
	if err != nil || n > 64<<10 {
		return true
	}
	stamp := make([]byte, n)
	if _, err := io.ReadFull(r, stamp); err != nil {
		return true
	}
	lines := strings.Split(string(stamp), "\n")
	if len(lines) < 3 {
		return true
	}
	for _, line := range lines[2:] {
		was, source, ok := strings.Cut(line, "\t")
		if now, _ := fileState(source); !ok || now != was {
			return true
		}
	}
	return false
}

// eachQA is Client.eachQA for search, from the cache when it can.
func (s *searchCache) eachQA(session Session, maxLine, maxTurn int, st *readStats, read func(*readStats, func(QARecord)), emit func(QARecord)) {
	path := s.path(session)
	stamp, settled := s.stamp(session)
	records, dirty, ok := s.load(path, stamp, maxLine, maxTurn)
	if ok && !dirty {
		s.hits.Add(1)
		for _, r := range records {
			r.SessionID, r.Folder = session.ID, session.Workspace
			emit(r)
		}
		return
	}
	if ok {
		s.withheld.Add(1)
	} else {
		s.misses.Add(1)
	}

	var w *entryWriter
	if !ok && settled && session.Modified.UnixNano() >= s.floor && s.size.Load() < 2*s.max {
		w = s.create(path, stamp)
	}
	local := &readStats{}
	read(local, func(qa QARecord) {
		if w != nil {
			w.add(qa)
		}
		emit(qa)
	})
	incomplete := local.longLines.Load() + local.cutTurns.Load() + local.unreadable.Load()
	st.longLines.Add(local.longLines.Load())
	st.cutTurns.Add(local.cutTurns.Load())
	st.unreadable.Add(local.unreadable.Load())
	if w == nil {
		return
	}
	// A canceled read stops part way, and a source may have changed meanwhile.
	after, _ := s.stamp(session)
	if incomplete > 0 || s.c.canceled() != nil || after != stamp {
		w.abort()
		return
	}
	if n, ok := w.commit(session.Modified, local.longest.Load(), local.largest.Load()); ok {
		s.size.Add(n)
		s.wrote.Add(1)
	}
}

// load reads an entry that is whole, current and complete under these limits.
func (s *searchCache) load(path, stamp string, maxLine, maxTurn int) (records []QARecord, dirty, ok bool) {
	data, ok := readEntry(path)
	if !ok {
		return nil, false, false
	}
	d := entryReader{s: data}
	gotStamp, flags := d.str(), d.num()
	if d.bad || gotStamp != stamp {
		return nil, false, false
	}
	if flags&entryDirty != 0 {
		return nil, true, true
	}
	for {
		switch d.num() {
		case 0:
			// The longest line and largest turn of the source: under limits
			// that hold both, reading it now would give these same records.
			line, turn := d.num(), d.num()
			if d.bad || d.s != "" || line > uint64(maxLine) || turn > uint64(maxTurn) {
				return nil, false, false
			}
			return records, false, true
		case 1:
			q, a, at := d.str(), d.str(), d.str()
			// The time outlives the turn in a hit, the text does not.
			records = append(records, QARecord{Q: q, A: a, Time: strings.Clone(at)})
		default:
			return nil, false, false
		}
		if d.bad {
			return nil, false, false
		}
	}
}

// readEntry returns an entry's body after checking its header and checksum. It
// reads straight into one string, which the records then share.
func readEntry(path string) (string, bool) {
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() < int64(len(cacheMagic))+4 || info.Size() > 2*maxEntry {
		return "", false
	}
	var head [len(cacheMagic)]byte
	if _, err := io.ReadFull(file, head[:]); err != nil || string(head[:]) != cacheMagic {
		return "", false
	}
	var body strings.Builder
	n := info.Size() - int64(len(head)) - 4
	body.Grow(int(n))
	sum := crc32.New(castagnoli)
	_, _ = sum.Write(head[:])
	if _, err := io.CopyN(io.MultiWriter(&body, sum), file, n); err != nil {
		return "", false
	}
	var tail [4]byte
	if _, err := io.ReadFull(file, tail[:]); err != nil || binary.LittleEndian.Uint32(tail[:]) != sum.Sum32() {
		return "", false
	}
	return body.String(), true
}

type entryReader struct {
	s   string
	bad bool
}

func (d *entryReader) num() uint64 {
	var v uint64
	for i := 0; i < len(d.s) && i < binary.MaxVarintLen64; i++ {
		v |= uint64(d.s[i]&0x7f) << (7 * i)
		if d.s[i] < 0x80 {
			d.s = d.s[i+1:]
			return v
		}
	}
	d.bad, d.s = true, ""
	return 0
}

func (d *entryReader) str() string {
	n := d.num()
	if d.bad || n > uint64(len(d.s)) {
		d.bad, d.s = true, ""
		return ""
	}
	v := d.s[:n]
	d.s = d.s[n:]
	return v
}

// entryWriter streams an entry to a temp file that is renamed into place, so a
// killed run leaves no half entry.
type entryWriter struct {
	path          string
	stamp         string
	file          *os.File
	w             *bufio.Writer
	sum           hash.Hash32
	size          int64
	text          int
	dirty, failed bool
}

func (s *searchCache) create(path, stamp string) *entryWriter {
	w := &entryWriter{path: path, stamp: stamp}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil
	}
	if !w.start(0) {
		return nil
	}
	return w
}

// start (re)writes the temp file from its header.
func (w *entryWriter) start(flags uint64) bool {
	if w.file == nil {
		file, err := os.OpenFile(w.path+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return false
		}
		w.file = file
	} else if w.file.Truncate(0) != nil {
		return false
	} else if _, err := w.file.Seek(0, io.SeekStart); err != nil {
		return false
	}
	w.w, w.sum, w.size = bufio.NewWriter(w.file), crc32.New(castagnoli), 0
	w.write(cacheMagic)
	w.str(w.stamp)
	w.num(flags)
	return true
}

func (w *entryWriter) write(s string) {
	if _, err := io.WriteString(w.w, s); err != nil {
		w.failed = true
	}
	_, _ = io.WriteString(w.sum, s)
	w.size += int64(len(s))
}

func (w *entryWriter) num(v uint64) {
	var buf [binary.MaxVarintLen64]byte
	w.write(string(buf[:binary.PutUvarint(buf[:], v)]))
}

func (w *entryWriter) str(s string) {
	w.num(uint64(len(s)))
	w.write(s)
}

func (w *entryWriter) add(qa QARecord) {
	if w.dirty || w.failed {
		return
	}
	w.text += len(qa.Q) + len(qa.A)
	switch {
	case hasSecret(qa.Q) || hasSecret(qa.A):
		// Replace what was written with a mark that says to read the source.
		w.dirty = true
		w.failed = !w.start(entryDirty)
	case w.text > maxEntry:
		w.failed = true
	default:
		w.num(1)
		w.str(qa.Q)
		w.str(qa.A)
		w.str(qa.Time)
	}
}

func (w *entryWriter) abort() {
	_ = w.file.Close()
	_ = os.Remove(w.path + ".tmp")
}

// commit puts the entry in place, dated as its session so that the oldest
// sessions are the first dropped.
func (w *entryWriter) commit(modified time.Time, longestLine, largestTurn int64) (int64, bool) {
	if !w.dirty {
		w.num(0)
		w.num(uint64(longestLine))
		w.num(uint64(largestTurn))
	}
	var sum [4]byte
	binary.LittleEndian.PutUint32(sum[:], w.sum.Sum32())
	_, err := w.w.Write(sum[:])
	if err = errors.Join(err, w.w.Flush(), w.file.Close()); err != nil || w.failed {
		_ = os.Remove(w.path + ".tmp")
		return 0, false
	}
	_ = os.Chtimes(w.path+".tmp", modified, modified)
	// Not synced: an entry cut by a power failure fails its checksum.
	if os.Rename(w.path+".tmp", w.path) != nil {
		_ = os.Remove(w.path + ".tmp")
		return 0, false
	}
	return w.size + 4, true
}

// finish drops entries that can never be used again and keeps the cache within
// its size. searched are the sessions this search read or wrote entries for.
func (s *searchCache) finish(searched []Session) {
	current := make(map[string]bool, len(searched))
	for _, session := range searched {
		current[s.path(session)] = true
	}
	entries := cacheEntries(s.dir)
	unsearched := 0
	for _, e := range entries {
		if !current[e.path] {
			unsearched++
		}
	}
	// A deleted session's text must not stay, whatever was searched. Checking
	// thousands of entries costs more than a narrow search, so then it is done
	// once an hour; a search of everything leaves few to check and always does.
	marker := filepath.Join(s.dir, "swept")
	info, err := os.Stat(marker)
	sweep := unsearched <= sweepAlways || err != nil || time.Since(info.ModTime()) >= sweepEvery
	if sweep && unsearched > sweepAlways {
		_ = os.WriteFile(marker, nil, 0o600)
	}
	var total int64
	kept := entries[:0]
	for _, e := range entries {
		if sweep && !current[e.path] && stale(e.path) {
			_ = os.Remove(e.path)
			continue
		}
		kept = append(kept, e)
		total += e.size
	}
	entries = kept
	if total > s.max {
		sort.Slice(entries, func(i, j int) bool { return entries[i].mod.Before(entries[j].mod) })
		i := 0
		for ; i < len(entries) && total > s.max; i++ {
			_ = os.Remove(entries[i].path)
			total -= entries[i].size
		}
		if i < len(entries) {
			floor := strconv.FormatInt(s.max, 10) + " " + strconv.FormatInt(entries[i].mod.UnixNano(), 10)
			_ = os.WriteFile(filepath.Join(s.dir, "floor"), []byte(floor), 0o600)
		}
	}
	s.c.log.debugf("cache hits=%d misses=%d secret=%d written=%d bytes=%d", s.hits.Load(), s.misses.Load(), s.withheld.Load(), s.wrote.Load(), total)
}

// hasSecret reports whether RedactSecrets would hide part of text. The regular
// expressions are slow, so text without any word they need is passed first.
func hasSecret(text string) bool {
	if !secretWords.MatchString(text) {
		return false
	}
	for _, p := range secretPatterns {
		if p.MatchString(text) {
			return true
		}
	}
	return false
}

// secretWords holds something every match of every secret pattern contains.
var secretWords = regexp.MustCompile(`-----BEGIN|sk-|gh[pousr]_|github_pat_|AKIA|AIza|xox|eyJ|(?i:bearer|api|secret|token|passw|pwd|credential)`)
