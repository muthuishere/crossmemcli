package crossmem

import (
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/muthuishere/crossmemcli/internal/budget"
)

// The gate lets one heavy command run at a time per user, across processes, so
// the memory budget of one command is the budget of all of them. It is a lock
// the kernel drops when its holder exits, however it exits, so a killed holder
// never leaves it stuck.

// lockDirEnv moves the lock, for tests.
const lockDirEnv = "CROSSMEM_LOCK_DIR"

func lockDir() string {
	if dir := os.Getenv(lockDirEnv); dir != "" {
		return dir
	}
	if cache, err := os.UserCacheDir(); err == nil {
		return filepath.Join(cache, "crossmemcli")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("crossmemcli-%d", os.Getuid()))
}

func openLock(dir string) (*os.File, error) {
	path := filepath.Join(dir, "heavy.lock")
	mkErr := os.MkdirAll(dir, 0o700)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		return f, nil
	}
	// A read-only sandbox can still lock a file that already exists.
	if f, roErr := os.Open(path); roErr == nil {
		return f, nil
	}
	if mkErr != nil {
		err = mkErr
	}
	return nil, fmt.Errorf("crossmem: cannot open the lock that keeps memory use bounded: %w", err)
}

// Processes can be configured differently, and they share one total: the
// lowest among the commands running or waiting when the holder starts. Each
// says what it may use in a file it keeps locked for as long as it runs.

// announce records this process's total and returns how to withdraw it. It is
// best effort: without it the process still honours its own setting.
func announce(dir string, total int64) func() {
	dir = filepath.Join(dir, "limits")
	if os.MkdirAll(dir, 0o700) != nil {
		return func() {}
	}
	f, err := os.CreateTemp(dir, "p-*")
	if err != nil {
		return func() {}
	}
	if ok, err := tryLock(f); ok && err == nil {
		_, _ = fmt.Fprintf(f, "%d", total)
	}
	return func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}
}

// lowestAnnounced is the smallest total any live process announced, or total.
// Files left by killed processes are no longer locked, and are removed.
func lowestAnnounced(dir string, total int64) int64 {
	paths, err := filepath.Glob(filepath.Join(dir, "limits", "p-*"))
	if err != nil {
		return total
	}
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(f, 32))
		v, err := strconv.ParseInt(string(data), 10, 64)
		if err == nil && v > 0 {
			// Only a live process holds its lock.
			if ok, lockErr := tryLock(f); ok && lockErr == nil {
				_ = f.Close()
				_ = os.Remove(path)
				continue
			}
			total = min(total, v)
		}
		_ = f.Close()
	}
	return total
}

// ownTotal is what this process's config and environment allow.
func (c *Client) ownTotal() int64 { return budget.Total(c.config.Memory.Percent) }

// plan is how to spend the budget: the shared total while holding the gate.
func (c *Client) plan() budget.Plan {
	total := c.ownTotal()
	if c.granted != nil {
		if shared := c.granted.Load(); shared > 0 {
			total = min(total, shared)
		}
	}
	return budget.For(total)
}

// HeapLimit is the soft Go heap limit for a command run on the default client.
func HeapLimit() int64 { return defaultClient().HeapLimit() }

// HeapLimit is the share of the budget meant for the Go heap. The library never
// calls debug.SetMemoryLimit, which is process-wide; a host that wants the
// backstop may pass it this value.
func (c *Client) HeapLimit() int64 { return c.plan().Heap }

// MemoryLimit is the memory setting in effect, for `crossmem config`.
type MemoryLimit struct {
	Percent float64 `json:"percent"`
	// Set says the percent comes from the config, not from the default.
	Set bool `json:"set"`
	// Total is the bytes this process's setting allows all processes together.
	Total int64  `json:"totalBytes"`
	Note  string `json:"note,omitempty"`
}

// MemoryLimits reports the default client's setting, which the package-level
// functions run under.
func MemoryLimits() MemoryLimit { return defaultClient().MemoryLimit() }

// MemoryLimit reports the limit this client's calls run under. Another crossmem
// process with a lower one lowers it further while both are running.
func (c *Client) MemoryLimit() MemoryLimit {
	percent := c.config.Memory.Percent
	set := percent > 0
	if !set {
		percent = budget.Default()
	}
	return MemoryLimit{Set: set, Percent: percent, Total: c.ownTotal(), Note: c.config.Memory.Note}
}

// heavy waits for the gate and returns the function that opens it again. Waiting
// holds almost no memory: callers take the gate before they list or read
// anything.
func (c *Client) heavy() (func(), error) {
	if _, ok := inCallback.Load(goroutineID()); ok {
		return nil, ErrInCallback
	}
	if note := c.config.Memory.Note; note != "" {
		c.notice("%s", note)
	}
	dir := lockDir()
	f, err := openLock(dir)
	if err != nil {
		return nil, err
	}
	own := c.ownTotal()
	withdraw := announce(dir, own)
	release := func() {
		withdraw()
		// Closing the file releases the lock.
		_ = f.Close()
	}
	start, told := time.Now(), time.Time{}
	for {
		if err := c.canceled(); err != nil {
			release()
			return nil, err
		}
		ok, err := tryLock(f)
		if err != nil {
			release()
			return nil, fmt.Errorf("crossmem: lock %s: %w", f.Name(), err)
		}
		if ok {
			if !told.IsZero() {
				c.log.debugf("gate acquired after=%s", time.Since(start).Round(time.Millisecond))
			}
			if c.granted != nil {
				c.granted.Store(lowestAnnounced(dir, own))
			}
			return func() {
				if c.granted != nil {
					c.granted.Store(0)
				}
				release()
			}, nil
		}
		if told.IsZero() {
			c.notice("another crossmem command is running; waiting for it to finish (Ctrl-C to stop)")
			told = time.Now()
		} else if time.Since(told) > 30*time.Second {
			c.notice("still waiting after %s", time.Since(start).Round(time.Second))
			told = time.Now()
		}
		select {
		case <-c.context().Done():
		case <-time.After(50*time.Millisecond + rand.N(100*time.Millisecond)):
		}
	}
}

// gated runs fn while holding the gate.
func gated[T any](c *Client, fn func() (T, error)) (T, error) {
	release, err := c.heavy()
	if err != nil {
		var zero T
		return zero, err
	}
	defer release()
	return fn()
}
