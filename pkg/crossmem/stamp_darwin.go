package crossmem

import (
	"fmt"
	"os"
	"syscall"
)

// fileIdentity adds the inode and change time, which a rewrite that restores
// size and modification time still moves.
func fileIdentity(info os.FileInfo) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d %d %d", st.Ino, st.Ctimespec.Sec, st.Ctimespec.Nsec)
	}
	return ""
}
