//go:build !darwin && !linux

package crossmem

import "os"

// fileIdentity is empty where the standard library offers no change time: size
// and modification time decide.
func fileIdentity(os.FileInfo) string { return "" }
