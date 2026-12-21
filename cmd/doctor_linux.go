package cmd

import (
	"os"
	"regexp"
	"strings"
	"syscall"
)

// networkFilesystems names the network filesystems by their statfs magic.
var networkFilesystems = map[uint32]string{
	0x6969:     "nfs",
	0x517b:     "smb",
	0xff534d42: "cifs",
	0xfe534d42: "smb2",
	0x01021997: "9p",
}

// wslWindowsDrive matches where WSL mounts Windows' drives.
var wslWindowsDrive = regexp.MustCompile(`^/mnt/[a-z]($|/)`)

// slowFilesystem names the slow filesystem path is on, or "": a network
// filesystem, or a Windows drive mounted in WSL.
func slowFilesystem(path string) string {
	if wslWindowsDrive.MatchString(path) {
		if data, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil &&
			strings.Contains(strings.ToLower(string(data)), "microsoft") {
			return "a Windows drive mounted in WSL (" + wslWindowsDrive.FindString(path) + ")"
		}
	}
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return ""
	}
	if name, ok := networkFilesystems[uint32(st.Type)]; ok {
		return "a network filesystem (" + name + ")"
	}
	return ""
}
