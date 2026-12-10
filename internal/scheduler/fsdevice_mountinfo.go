package scheduler

import (
	"errors"
	"path"
	"strconv"
	"strings"
)

// sameLinuxFilesystemMeta compares Linux device and mount IDs. Separate bind mounts
// of the same device share Dev but have distinct mount IDs and return EXDEV on
// link/rename. Unavailable mount IDs return an error so callers budget a copy.
func sameLinuxFilesystemMeta(srcDev, dstDev, srcMntID, dstMntID uint64, hasSrcMnt, hasDstMnt bool) (bool, error) {
	if !hasSrcMnt || !hasDstMnt {
		return false, errors.New("linux mount id metadata unavailable")
	}
	return srcDev == dstDev && srcMntID == dstMntID, nil
}

// parseMountInfoForPath parses /proc/self/mountinfo using strict ASCII-space
// field splitting and returns the mount ID for the deepest mount point covering
// resolvedPath (preferring later entries on exact-length ties for over-mounts).
func parseMountInfoForPath(data []byte, resolvedPath string) (uint64, bool) {
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(resolvedPath), "\\", "/"))
	if !strings.HasPrefix(cleaned, "/") {
		return 0, false
	}

	var (
		bestLen   = -1
		bestMntID uint64
		found     bool
	)

	lines := strings.Split(string(data), "\n")
	for _, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" {
			continue
		}
		fields := strings.Split(line, " ")
		if len(fields) < 7 {
			continue
		}
		hasSeparator := false
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				hasSeparator = true
				break
			}
		}
		if !hasSeparator {
			continue
		}

		mntID, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		mp := path.Clean(unescapeMountInfoPath(fields[4]))
		if !strings.HasPrefix(mp, "/") {
			continue
		}
		if !mountPointCoversPath(mp, cleaned) {
			continue
		}
		if len(mp) >= bestLen {
			bestLen = len(mp)
			bestMntID = mntID
			found = true
		}
	}
	return bestMntID, found
}

func mountPointCoversPath(mountPoint, targetPath string) bool {
	if targetPath == mountPoint {
		return true
	}
	if mountPoint == "/" {
		return strings.HasPrefix(targetPath, "/")
	}
	return strings.HasPrefix(targetPath, mountPoint+"/")
}

func unescapeMountInfoPath(raw string) string {
	if !strings.ContainsRune(raw, '\\') {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+3 < len(raw) &&
			isOctalDigit(raw[i+1]) && isOctalDigit(raw[i+2]) && isOctalDigit(raw[i+3]) {
			v := (raw[i+1]-'0')*64 + (raw[i+2]-'0')*8 + (raw[i+3] - '0')
			b.WriteByte(v)
			i += 3
			continue
		}
		b.WriteByte(raw[i])
	}
	return b.String()
}

func isOctalDigit(c byte) bool {
	return c >= '0' && c <= '7'
}
