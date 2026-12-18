package library

import (
	"golang.org/x/sys/unix"
)

// parentSharesRules is true: a macOS volume folds case, or does not, for
// every folder on it.
const parentSharesRules = true

// pcCaseSensitive is _PC_CASE_SENSITIVE of pathconf(2).
const pcCaseSensitive = 11

// ownRules asks the volume of dir whether it tells case apart. Whether it
// tells normalization forms apart is left to probing.
func ownRules(dir string) (r spellingRules, caseKnown, formKnown bool) {
	v, err := unix.Pathconf(dir, pcCaseSensitive)
	if err != nil {
		return spellingRules{}, false, false
	}
	return spellingRules{foldsCase: v == 0}, true, false
}
