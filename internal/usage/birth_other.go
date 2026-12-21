//go:build !darwin && !linux && !windows

package usage

import "time"

func birthTime(string) time.Time { return time.Time{} }
