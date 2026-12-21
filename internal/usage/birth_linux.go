package usage

import (
	"time"

	"golang.org/x/sys/unix"
)

func birthTime(path string) time.Time {
	var st unix.Statx_t
	if unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_BTIME, &st) != nil || st.Mask&unix.STATX_BTIME == 0 {
		return time.Time{} // an older kernel, or a file system that doesn't record it
	}
	return known(time.Unix(st.Btime.Sec, int64(st.Btime.Nsec)))
}
