// Package mounts tells mount points apart from the directories around them,
// including bind mounts of the same filesystem.
package mounts

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"
)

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
