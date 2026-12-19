package download

import "os"

// systemMountInfo is the process's own mount table.
func systemMountInfo() ([]byte, error) {
	return os.ReadFile("/proc/self/mountinfo")
}
