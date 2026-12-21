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
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}
	}
	return known(time.Unix(st.Birthtimespec.Unix()))
}
