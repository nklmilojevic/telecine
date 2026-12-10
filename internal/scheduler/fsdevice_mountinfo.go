package scheduler

import (
	"errors"
	"path"
	"strconv"
	"strings"
)

// sameLinuxFilesystemMeta compares Linux device and mount IDs for rename/link compatibility.
// Separate bind mounts of the same device share Dev but have distinct mount IDs and return
// EXDEV on link/rename. Unavailable mount IDs return an error so callers budget a copy.
func sameLinuxFilesystemMeta(srcDev, dstDev, srcMntID, dstMntID uint64, hasSrcMnt, hasDstMnt bool) (bool, error) {
	if !hasSrcMnt || !hasDstMnt {
		return false, errors.New("linux mount id metadata unavailable")
	}
	return srcDev == dstDev && srcMntID == dstMntID, nil
}

// sameLinuxSharedCapacity reports whether two Linux paths share underlying filesystem
// free-space capacity (equal st_dev), regardless of whether they sit on distinct bind mounts.
func sameLinuxSharedCapacity(srcDev, dstDev uint64) bool {
	return srcDev == dstDev
}

type mountInfoEntry struct {
	id       uint64
	parentID uint64
	mp       string
	order    int
}

// parseMountInfoForPath parses /proc/self/mountinfo using strict ASCII-space
// field splitting, preserves literal characters (spaces, tabs, backslashes) in
// Linux paths, and walks the visible mount tree from root so submounts hidden
// underneath an overmount or shallower sibling mount are ignored.
func parseMountInfoForPath(data []byte, resolvedPath string) (uint64, bool) {
	if resolvedPath == "" || !strings.HasPrefix(resolvedPath, "/") {
		return 0, false
	}
	cleaned := path.Clean(resolvedPath)
	if !strings.HasPrefix(cleaned, "/") {
		return 0, false
	}

	lines := strings.Split(string(data), "\n")
	entries := make([]mountInfoEntry, 0, len(lines))
	byID := make(map[uint64]mountInfoEntry, len(lines))
	children := make(map[uint64][]mountInfoEntry)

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
		parentID, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		mp := path.Clean(unescapeMountInfoPath(fields[4]))
		if !strings.HasPrefix(mp, "/") {
			continue
		}
		entry := mountInfoEntry{
			id:       mntID,
			parentID: parentID,
			mp:       mp,
			order:    len(entries),
		}
		entries = append(entries, entry)
		byID[mntID] = entry
		children[parentID] = append(children[parentID], entry)
	}
	if len(entries) == 0 {
		return 0, false
	}

	// Pick the starting root mount: prefer the shallowest orphan mount (parentID not in
	// mountinfo) covering cleaned, with later entries winning exact-length ties.
	var (
		root    mountInfoEntry
		hasRoot bool
	)
	for _, e := range entries {
		if _, hasParent := byID[e.parentID]; hasParent {
			continue
		}
		if !mountPointCoversPath(e.mp, cleaned) {
			continue
		}
		if !hasRoot || len(e.mp) < len(root.mp) || (len(e.mp) == len(root.mp) && e.order > root.order) {
			root = e
			hasRoot = true
		}
	}
	if !hasRoot {
		// Fallback for synthetic mountinfo where root's parentID self-references or loops.
		for _, e := range entries {
			if !mountPointCoversPath(e.mp, cleaned) {
				continue
			}
			if !hasRoot || len(e.mp) < len(root.mp) || (len(e.mp) == len(root.mp) && e.order > root.order) {
				root = e
				hasRoot = true
			}
		}
	}
	if !hasRoot {
		return 0, false
	}

	visited := map[uint64]bool{root.id: true}
	cur := root
	for {
		// Follow any stacked overmounts attached directly at the current mount point.
		for {
			var (
				over    mountInfoEntry
				hasOver bool
			)
			for _, ch := range children[cur.id] {
				if ch.mp == cur.mp && !visited[ch.id] {
					if !hasOver || ch.order > over.order {
						over = ch
						hasOver = true
					}
				}
			}
			if !hasOver {
				break
			}
			visited[over.id] = true
			cur = over
		}

		// Descend into the shallowest visible child mount covering cleaned (matching Linux
		// VFS path walk: crossing a shallower mount hides deeper sibling mounts on cur).
		var (
			next    mountInfoEntry
			hasNext bool
		)
		for _, ch := range children[cur.id] {
			if visited[ch.id] || len(ch.mp) <= len(cur.mp) {
				continue
			}
			if !mountPointCoversPath(ch.mp, cleaned) {
				continue
			}
			if !hasNext || len(ch.mp) < len(next.mp) || (len(ch.mp) == len(next.mp) && ch.order > next.order) {
				next = ch
				hasNext = true
			}
		}
		if !hasNext {
			return cur.id, true
		}
		visited[next.id] = true
		cur = next
	}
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
