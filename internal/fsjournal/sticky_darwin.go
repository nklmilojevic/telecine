package fsjournal

import "os"

// currentStickyCaller describes this process. On macOS root overrides the
// sticky bit.
func currentStickyCaller() stickyCaller {
	euid := os.Geteuid()
	return stickyCaller{euid: euid, overrides: euid == 0}
}
