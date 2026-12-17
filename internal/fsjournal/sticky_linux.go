package fsjournal

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// currentStickyCaller describes this process. Linux lets a process override
// the sticky bit only with CAP_FOWNER, which root may lack, and only for an
// inode whose owner and group map into the process's user namespace.
func currentStickyCaller() stickyCaller {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	overrides := unix.Capget(&hdr, &data[0]) == nil && data[0].Effective&(1<<unix.CAP_FOWNER) != 0
	c := stickyCaller{euid: os.Geteuid(), overrides: overrides}
	if !overrides {
		// Without the override no entry's IDs matter.
		return c
	}
	uidMap, uerr := os.ReadFile("/proc/self/uid_map")
	gidMap, gerr := os.ReadFile("/proc/self/gid_map")
	overflowUID, uidKnown := overflowID("/proc/sys/kernel/overflowuid")
	overflowGID, gidKnown := overflowID("/proc/sys/kernel/overflowgid")
	c.mapped = func(uid, gid uint32) bool {
		// Maps that cannot be read prove nothing.
		return uerr == nil && gerr == nil &&
			mapsID(string(uidMap), uid, overflowUID, uidKnown) && mapsID(string(gidMap), gid, overflowGID, gidKnown)
	}
	return c
}

// overflowID is the ID the kernel reports for one that does not map into
// the namespace, and whether it could be read.
func overflowID(path string) (uint32, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	id, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(id), true
}
