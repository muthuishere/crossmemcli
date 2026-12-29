//go:build !unix && !windows

package crossmem

import "os"

// No file locks on this platform.
func tryLock(*os.File) (bool, error) { return true, nil }
