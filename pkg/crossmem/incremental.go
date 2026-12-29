package crossmem

import (
	"bufio"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const exportStateName = "export-state.json"

// resumeOverlap is re-read on every incremental run: a store may stamp a turn
// slightly before it becomes visible. Merging makes re-reading harmless.
const resumeOverlap = 10 * time.Minute

type exportState struct {
	LastExport string `json:"lastExport"`
}

// parseSince reads an export cutoff: a date (YYYY-MM-DD, midnight UTC; day is
// true), an RFC 3339 time, or an age before now such as 36h, 7d or 2w.
func parseSince(value string, now time.Time) (at time.Time, day bool, err error) {
	if t, err := time.Parse(exportDateLayout, value); err == nil {
		return t, true, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return t.UTC(), false, nil
	}
	if n := len(value); n > 1 {
		unit := map[byte]time.Duration{'d': 24 * time.Hour, 'w': 7 * 24 * time.Hour}[value[n-1]]
		if unit > 0 {
			if count, err := strconv.Atoi(value[:n-1]); err == nil && count >= 0 && count < 100000 {
				return now.Add(-time.Duration(count) * unit).UTC(), false, nil
			}
		}
	}
	if d, err := time.ParseDuration(value); err == nil && d >= 0 {
		return now.Add(-d).UTC(), false, nil
	}
	return time.Time{}, false, fmt.Errorf("invalid since %q (want YYYY-MM-DD, an RFC 3339 time, or an age like 24h or 7d)", value)
}

// resumePoint is where an incremental run starts: since when given, else just
// before the last successful run. Zero means everything.
func resumePoint(out string, since string, now time.Time) (time.Time, error) {
	if since = strings.TrimSpace(since); since != "" {
		at, _, err := parseSince(since, now)
		return at, err
	}
	data, err := os.ReadFile(filepath.Join(out, exportStateName))
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	var st exportState
	// An unreadable state only costs a full run.
	if json.Unmarshal(data, &st) != nil {
		return time.Time{}, nil
	}
	last := parseStamp(st.LastExport)
	if last.IsZero() {
		return time.Time{}, nil
	}
	return last.Add(-resumeOverlap), nil
}

func writeExportState(out string, at time.Time) error {
	data, err := json.MarshalIndent(exportState{LastExport: at.UTC().Format(time.RFC3339Nano)}, "", "  ")
	if err != nil {
		return err
	}
	return replaceFile(filepath.Join(out, exportStateName), func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))
		return err
	})
}

// replaceFile writes path through a temp file beside it, so a killed run leaves
// the old content.
func replaceFile(path string, write func(io.Writer) error) error {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	tmp := path + ".new"
	_ = os.Remove(tmp)
	file, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	defer file.Close()
	w := bufio.NewWriterSize(file, writeBufSize)
	if err := write(w); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// exported is a pair from this run, held by where it is rather than by its text.
type exported struct {
	at     int64
	n      int
	time   string
	q      [sha1.Size]byte
	text   int // bytes of question and answer
	msgs   int // bytes of messages
	taken  bool
	repeat bool // the same turn appeared earlier in this run
}

type mergeRecord struct {
	SessionID string `json:"sessionId"`
	Time      string `json:"time"`
	Q         string `json:"q"`
	A         string `json:"a"`
	Messages  []struct {
		Content string `json:"content"`
	} `json:"messages"`
}

func (r mergeRecord) sizes() (text, msgs int) {
	for _, m := range r.Messages {
		msgs += len(m.Content)
	}
	return len(r.Q) + len(r.A), msgs
}

// mergeExport adds this run's pairs to dest and returns how many were new. A
// pair is the same turn as one already there when session, time and question
// match; it then takes that line's place, unless it holds less text (the store
// was compacted, or the turn was cut). Lines this run did not produce stay.
//
// Two stores need a looser match for the lines that have no exact one. Copilot
// in VS Code stamps no turns, so their time moves as the session grows: the
// question matches. Antigravity's search index, which earlier releases read,
// clips long questions: the time matches.
//
// Neither file is held in memory, only an entry per new pair.
func (c *Client) mergeExport(fresh, dest string, sessions []Session, replaced bool) (int, error) {
	providers := map[string]string{}
	for _, s := range sessions {
		providers[s.ID] = s.Provider
	}

	bySession := map[string][]*exported{}
	var order []*exported
	var offset int64
	err := c.eachStoredLine(fresh, func(_ int, line []byte, rec mergeRecord) error {
		e := &exported{at: offset, n: len(line), time: rec.Time, q: sha1.Sum([]byte(rec.Q))}
		e.text, e.msgs = rec.sizes()
		offset += int64(len(line))
		for _, prev := range bySession[rec.SessionID] {
			if prev.time == e.time && prev.q == e.q {
				if e.text > prev.text || e.text == prev.text && e.msgs > prev.msgs {
					prev.at, prev.n, prev.text, prev.msgs = e.at, e.n, e.text, e.msgs
				}
				return nil
			}
		}
		bySession[rec.SessionID] = append(bySession[rec.SessionID], e)
		order = append(order, e)
		return nil
	})
	if err != nil {
		return 0, err
	}

	// Decide which line of dest each new pair replaces: exact matches first, so
	// a looser one cannot take a pair that belongs to another line.
	type match struct {
		e    *exported
		keep bool // the line in dest holds more, and stays
	}
	matches := map[int]match{}
	pair := func(line int, rec mergeRecord, same func(*exported) bool) {
		for _, e := range bySession[rec.SessionID] {
			if !e.taken && same(e) {
				e.taken = true
				text, msgs := rec.sizes()
				keep := !replaced && (text > e.text || text == e.text && msgs > e.msgs)
				matches[line] = match{e, keep}
				return
			}
		}
	}
	loose := false
	err = c.eachStoredLine(dest, func(n int, _ []byte, rec mergeRecord) error {
		q := sha1.Sum([]byte(rec.Q))
		pair(n, rec, func(e *exported) bool { return e.time == rec.Time && e.q == q })
		p := providers[rec.SessionID]
		loose = loose || p == "agy" || p == "copilot"
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	if loose {
		err = c.eachStoredLine(dest, func(n int, _ []byte, rec mergeRecord) error {
			if _, done := matches[n]; done {
				return nil
			}
			switch providers[rec.SessionID] {
			case "agy":
				pair(n, rec, func(e *exported) bool { return e.time == rec.Time })
			case "copilot":
				q := sha1.Sum([]byte(rec.Q))
				pair(n, rec, func(e *exported) bool { return e.q == q })
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
	}

	src, err := os.Open(fresh)
	if err != nil {
		return 0, err
	}
	defer src.Close()
	added := 0
	err = replaceFile(dest, func(w io.Writer) error {
		write := func(e *exported) error {
			_, err := io.Copy(w, io.NewSectionReader(src, e.at, int64(e.n)))
			return err
		}
		err := c.eachStoredLine(dest, func(n int, line []byte, _ mergeRecord) error {
			if m, ok := matches[n]; ok && !m.keep {
				return write(m.e)
			}
			if _, err := w.Write(line); err != nil {
				return err
			}
			if line[len(line)-1] != '\n' {
				_, err := w.Write([]byte{'\n'})
				return err
			}
			return nil
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, e := range order {
			if !e.taken {
				added++
				if err := write(e); err != nil {
					return err
				}
			}
		}
		return c.canceled()
	})
	return added, err
}

// eachStoredLine calls fn with each line of a qa.jsonl, newline included, and
// what it says. A line that is not a record comes with a zero one. Lines are
// numbered from 0 and none is skipped, however long: this is the user's data.
func (c *Client) eachStoredLine(path string, fn func(n int, line []byte, rec mergeRecord) error) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	br := bufio.NewReaderSize(file, 256<<10)
	for n := 0; ; n++ {
		if err := c.canceled(); err != nil {
			return err
		}
		line, readErr := br.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		if len(line) > 0 {
			var rec mergeRecord
			done := admit(len(line))
			if json.Unmarshal(line, &rec) != nil {
				rec = mergeRecord{}
			}
			err := fn(n, line, rec)
			done()
			if err != nil {
				return err
			}
		}
		if readErr != nil {
			return nil
		}
	}
}
