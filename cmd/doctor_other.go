//go:build !darwin && !linux && !windows

package cmd

// slowFilesystem isn't checked on this platform.
func slowFilesystem(string) string { return "" }
