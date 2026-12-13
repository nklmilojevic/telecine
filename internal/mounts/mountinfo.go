// Package mounts tells mount points apart from the directories around them,
// including bind mounts of the same filesystem.
package mounts

import (
	"bufio"
	"bytes"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

func unescapeMountInfoPath(raw string) string {
	if !strings.ContainsRune(raw, '\\') {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+3 < len(raw) {
			if v, err := strconv.ParseUint(raw[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(raw[i])
	}
	return b.String()
}

func parseMountInfoLine(line string) (mountID uint64, mountPoint string, ok bool) {
	fields := strings.Split(line, " ")
	if len(fields) < 5 {
		return 0, "", false
	}
	id, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0, "", false
	}
	mp := path.Clean(unescapeMountInfoPath(fields[4]))
	if mp == "" || !strings.HasPrefix(mp, "/") {
		return 0, "", false
	}
	return id, mp, true
}

func parseFDInfoMountID(data []byte) (uint64, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		rest, ok := strings.CutPrefix(line, "mnt_id:")
		if !ok {
			continue
		}
		val := strings.Trim(rest, " \t\r")
		id, err := strconv.ParseUint(val, 10, 64)
		if err != nil {
			return 0, false
		}
		return id, true
	}
	return 0, false
}

type mountInfoTable struct {
	mounts map[string]uint64
}

func parseMountInfoTable(data []byte) (*mountInfoTable, error) {
	mounts := make(map[string]uint64)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		rawLine := strings.TrimSuffix(scanner.Text(), "\r")
		if strings.Trim(rawLine, " \t") == "" {
			continue
		}
		id, mp, ok := parseMountInfoLine(rawLine)
		if !ok {
			continue
		}
		// Later entries overwrite earlier ones at the same mount point so over-mounts win.
		mounts[mp] = id
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan mountinfo: %w", err)
	}
	return &mountInfoTable{mounts: mounts}, nil
}

func (t *mountInfoTable) lookup(targetPath string) (uint64, error) {
	if t == nil {
		return 0, fmt.Errorf("mountinfo table is nil")
	}
	cleanTarget := path.Clean(targetPath)
	if !strings.HasPrefix(cleanTarget, "/") {
		return 0, fmt.Errorf("mountinfo lookup requires absolute path, got %q", targetPath)
	}
	for cur := cleanTarget; ; {
		if id, ok := t.mounts[cur]; ok {
			return id, nil
		}
		if cur == "/" {
			break
		}
		next := path.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	return 0, fmt.Errorf("no mountinfo entry matches %q", cleanTarget)
}

func mountIDFromMountInfoData(data []byte, targetPath string) (uint64, error) {
	table, err := parseMountInfoTable(data)
	if err != nil {
		return 0, err
	}
	return table.lookup(targetPath)
}

func resolvePathWithoutFinalSymlink(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if abs == string(filepath.Separator) {
		return abs, nil
	}
	parent := filepath.Dir(abs)
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(abs)), nil
}
