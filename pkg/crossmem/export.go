package crossmem

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Export writes sessions' Q&A to <Out>/qa.jsonl, or train.jsonl with
// ExportFormatChat, as `crossmem export` does. The client's stores, memory
// limit and notices apply. Canceling ctx stops it, whether it is waiting for
// another crossmem command or reading, and leaves no partial file: whatever was
// at the destination stays.
func (c *Client) Export(ctx context.Context, opts ConvExportOptions) (ConvExportResult, error) {
	cc := c.with(ctx)
	return gated(cc, func() (ConvExportResult, error) { return cc.exportConversations(opts) })
}

// Import merges or copies a qa.jsonl, as `crossmem import` does.
func (c *Client) Import(ctx context.Context, opts ConvImportOptions) (ConvImportResult, error) {
	cc := c.with(ctx)
	return gated(cc, func() (ConvImportResult, error) { return cc.importConversations(opts) })
}

// ErrInCallback is returned by a method that needs the gate when it is called
// from an ExportPairs callback, which already holds it.
var ErrInCallback = errors.New("crossmem: cannot be called from inside an ExportPairs callback")

// ExportPairs hands every exported pair to fn instead of writing a file. The
// options filter and rewrite pairs as for Export; Out is unused and
// Incremental is not supported.
//
// fn is called one pair at a time, in no particular order. The gate is held
// until ExportPairs returns, so other crossmem commands wait while fn runs: keep
// it quick. fn must not call a method that reads sessions; on the goroutine it
// was called on that returns ErrInCallback, and from any other goroutine it
// would wait forever. An error from fn stops the export and is returned.
func (c *Client) ExportPairs(ctx context.Context, opts ConvExportOptions, fn func(QARecord) error) (ConvExportResult, error) {
	if opts.Incremental {
		return ConvExportResult{}, errors.New("crossmem: ExportPairs cannot be incremental")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	cc := c.with(ctx)
	return gated(cc, func() (ConvExportResult, error) {
		run, err := cc.newExportRun(opts)
		if err != nil {
			return ConvExportResult{}, err
		}
		sessions, err := run.list(time.Time{})
		if err != nil {
			return ConvExportResult{}, err
		}
		var failed error
		run.each(sessions, func(pair QARecord) {
			if failed != nil || cc.canceled() != nil {
				return
			}
			id := goroutineID()
			inCallback.Store(id, true)
			defer inCallback.Delete(id)
			if failed = fn(pair); failed != nil {
				stop()
				return
			}
			run.pairs++
		})
		result := run.result()
		result.Sessions = len(sessions)
		if failed != nil {
			return result, failed
		}
		return result, cc.canceled()
	})
}

// inCallback holds the goroutines currently running an ExportPairs callback.
var inCallback sync.Map

// goroutineID reads the number off the current stack; it is only used to tell a
// callback apart from other callers.
func goroutineID() uint64 {
	var buf [40]byte
	fields := strings.Fields(string(buf[:runtime.Stack(buf[:], false)]))
	if len(fields) < 2 {
		return 0
	}
	id, _ := strconv.ParseUint(fields[1], 10, 64)
	return id
}
