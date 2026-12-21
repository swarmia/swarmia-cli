package usage

import (
	"os"
	"syscall"
	"time"
)

func birthTime(path string) time.Time {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	d, ok := fi.Sys().(*syscall.Win32FileAttributeData)
	if !ok || d.CreationTime == (syscall.Filetime{}) {
		return time.Time{} // a file system that doesn't record it
	}
	return known(time.Unix(0, d.CreationTime.Nanoseconds()))
}
