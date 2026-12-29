package crossmem

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"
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

// heavy waits for the gate and returns the function that opens it again. Waiting
// holds almost no memory: callers take the gate before they list or read
// anything.
func (c *Client) heavy() (func(), error) {
	f, err := openLock(lockDir())
	if err != nil {
		return nil, err
	}
	start, told := time.Now(), time.Time{}
	for {
		if err := c.canceled(); err != nil {
			_ = f.Close()
			return nil, err
		}
		ok, err := tryLock(f)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("crossmem: lock %s: %w", f.Name(), err)
		}
		if ok {
			if !told.IsZero() {
				c.log.debugf("gate acquired after=%s", time.Since(start).Round(time.Millisecond))
			}
			// Closing the file releases the lock.
			return func() { _ = f.Close() }, nil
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
