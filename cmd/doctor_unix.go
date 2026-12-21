//go:build unix

package cmd

import (
	"os"
	"syscall"
)

// othersCanWrite says who else can write to dir: "" if no one but its owner,
// who is the current user.
func othersCanWrite(dir string) string {
	fi, err := os.Stat(dir)
	if err != nil {
		return ""
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return "it belongs to another user"
	}
	switch perm := fi.Mode().Perm(); {
	case perm&0o002 != 0:
		return "every user can write to it"
	case perm&0o020 != 0:
		return "its group can write to it"
	}
	return ""
}
