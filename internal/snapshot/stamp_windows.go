//go:build windows

package snapshot

import "os"

// fileID is 0: the file index needs a handle of its own, and NTFS mtimes are
// fine enough to show every write.
func fileID(os.FileInfo) uint64 { return 0 }
