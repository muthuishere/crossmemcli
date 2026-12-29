package crossmem

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
)

// bigBuffer is the largest line buffer kept for reuse.
const bigBuffer = 1 << 20

// bigLine admits one large line at a time. Decoding JSON can cost many times the
// line, and in-flight bytes count files, not that: several large lines decoded
// together would pass the budget however small the files are.
var bigLine sync.Mutex

// admit is called before decoding a line of n bytes; call the result when done.
func admit(n int) func() {
	if n <= bigBuffer {
		return func() {}
	}
	bigLine.Lock()
	return bigLine.Unlock
}

// eachLine calls fn with every non-blank line of r, trimmed. A line longer than
// maxLine bytes is discarded as it is read, so memory stays bounded however long
// it is; skipped counts those. The slice passed to fn is only valid during the
// call.
func eachLine(r io.Reader, maxLine int, fn func(line []byte)) (skipped int, err error) {
	br := bufio.NewReaderSize(r, 256<<10)
	var buf []byte
	over := false
	for {
		chunk, err := br.ReadSlice('\n')
		more := errors.Is(err, bufio.ErrBufferFull)
		if !over && len(buf)+len(chunk) > maxLine+1 {
			over, buf = true, nil
		}
		if more {
			if !over {
				buf = append(buf, chunk...)
			}
			continue
		}
		if over {
			skipped++
		} else {
			line := chunk
			if len(buf) > 0 {
				buf = append(buf, chunk...)
				line = buf
			}
			if line = bytes.TrimSpace(line); len(line) > 0 {
				done := admit(len(line))
				fn(line)
				done()
			}
		}
		over = false
		if cap(buf) > bigBuffer {
			buf = nil
		}
		buf = buf[:0]
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return skipped, err
		}
	}
}

// readStats counts what one operation could not read in full.
type readStats struct {
	longLines  atomic.Int64
	cutTurns   atomic.Int64
	unreadable atomic.Int64
	// longest and largest are the longest line read and the largest turn
	// kept: the limits under which the same text is read.
	longest atomic.Int64
	largest atomic.Int64
}

// raise makes v at least n.
func raise(v *atomic.Int64, n int) {
	for old := v.Load(); int64(n) > old && !v.CompareAndSwap(old, int64(n)); old = v.Load() {
	}
}

// report says, once, what was left out, so results are never silently short.
func (c *Client) report(st *readStats, maxLine, maxTurn int) {
	if n := st.longLines.Load(); n > 0 {
		c.notice("skipped %d transcript lines longer than %s; their text is not in the results", n, size(maxLine))
	}
	if n := st.cutTurns.Load(); n > 0 {
		c.notice("cut %d very large turns at %s", n, size(maxTurn))
	}
	if n := st.unreadable.Load(); n > 0 {
		c.notice("%d transcripts could not be read in full (CROSSMEM_DEBUG=1 for details)", n)
	}
}

func size(n int) string {
	if n < 1<<20 {
		return strconv.Itoa(n>>10) + " KiB"
	}
	return strconv.Itoa(n>>20) + " MiB"
}

// weighted bounds the summed size of the work in flight.
type weighted struct {
	mu   sync.Mutex
	cond *sync.Cond
	cap  int64
	used int64
}

func newWeighted(capacity int64) *weighted {
	w := &weighted{cap: capacity}
	w.cond = sync.NewCond(&w.mu)
	return w
}

// acquire waits until n units are free and returns what it took: an item larger
// than the whole capacity takes all of it, so it runs alone.
func (w *weighted) acquire(n int64) int64 {
	n = max(0, min(n, w.cap))
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.used+n > w.cap {
		w.cond.Wait()
	}
	w.used += n
	return n
}

func (w *weighted) release(n int64) {
	w.mu.Lock()
	w.used -= n
	w.mu.Unlock()
	w.cond.Broadcast()
}

// sqliteWeight stands for a database-backed session, whose Session.Bytes is the
// size of the whole database, not of the session.
const sqliteWeight = 16 << 20

// forEachSession runs fn over sessions with at most workers at once and at most
// inFlight bytes of transcripts open, stopping early when the call is canceled.
func (c *Client) forEachSession(sessions []Session, workers int, inFlight int64, fn func(index int, session Session)) {
	slots := make(chan struct{}, workers)
	bytesInFlight := newWeighted(inFlight)
	var wg sync.WaitGroup
	for i := range sessions {
		if c.canceled() != nil {
			break
		}
		slots <- struct{}{}
		weight := sessions[i].Bytes
		switch sessions[i].Provider {
		case "devin", "opencode", "agy", "copilot-cli":
			weight = sqliteWeight
		}
		taken := bytesInFlight.acquire(weight)
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { bytesInFlight.release(taken); <-slots }()
			fn(i, sessions[i])
		}(i)
	}
	wg.Wait()
}
