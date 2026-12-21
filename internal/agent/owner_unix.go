//go:build !windows

package agent

import (
	"errors"
	"os"
	"syscall"
)

// ownedByUser reports whether path is missing or belongs to the current user.
func ownedByUser(path string) bool {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
