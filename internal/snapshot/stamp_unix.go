//go:build unix

package snapshot

import (
	"os"
	"syscall"
)

// fileID is the inode of the file fi describes. Git replaces the index by
// renaming a new file over it, so its inode changes with every write, even
// where mtimes are too coarse to show it.
func fileID(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Ino)
	}
	return 0
}
