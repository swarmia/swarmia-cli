package cmd

import (
	"strings"
	"syscall"
)

// slowFilesystem names the network filesystem path is on, or "".
func slowFilesystem(path string) string {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return ""
	}
	var b strings.Builder
	for _, c := range st.Fstypename {
		if c == 0 {
			break
		}
		b.WriteByte(byte(c))
	}
	switch name := b.String(); name {
	case "nfs", "smbfs", "afpfs", "webdav", "cifs":
		return "a network filesystem (" + name + ")"
	}
	return ""
}
