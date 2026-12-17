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
	uidMap, uerr := os.ReadFile("/proc/self/uid_map")
	gidMap, gerr := os.ReadFile("/proc/self/gid_map")
	overflowUID, overflowGID := overflowID("/proc/sys/kernel/overflowuid"), overflowID("/proc/sys/kernel/overflowgid")
	mapped := func(uid, gid uint32) bool {
		// Maps that cannot be read prove nothing.
		return uerr == nil && gerr == nil &&
			idMapped(string(uidMap), uid, overflowUID) && idMapped(string(gidMap), gid, overflowGID)
	}
	return stickyCaller{euid: os.Geteuid(), overrides: overrides, mapped: mapped}
}

// overflowID is the ID the kernel reports for one that does not map into
// the namespace, 65534 unless configured otherwise.
func overflowID(path string) uint32 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 65534
	}
	id, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 32)
	if err != nil {
		return 65534
	}
	return uint32(id)
}
