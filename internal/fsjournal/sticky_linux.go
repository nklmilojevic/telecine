package fsjournal

import (
	"os"

	"golang.org/x/sys/unix"
)

// currentStickyCaller describes this process. Linux lets a process override
// the sticky bit only with CAP_FOWNER, which root may lack.
func currentStickyCaller() stickyCaller {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	overrides := unix.Capget(&hdr, &data[0]) == nil && data[0].Effective&(1<<unix.CAP_FOWNER) != 0
	return stickyCaller{euid: os.Geteuid(), overrides: overrides}
}
