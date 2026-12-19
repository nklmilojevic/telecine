package fsjournal

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// TempFileSuffix marks in-progress copies by name only; the suffix does
	// not prove the journal made a file. Startup recovery still sweeps every
	// such file under the configured roots, as the importer's cleanup did.
	TempFileSuffix = ".telecine.tmp"
	// HoldDirPrefix names the private directories a file is moved into
	// before it is verified and removed. Scanners must skip them.
	HoldDirPrefix = ".telecine-source-"

	maxNameLen      = 255
	holdDigestBytes = 8
)

// tempPathFor returns a deterministic temp path next to dst whose basename
// always ends in TempFileSuffix and never exceeds 255 bytes.
func tempPathFor(dst string) string {
	dir := filepath.Dir(dst)
	base := filepath.Base(dst)
	if len(base)+len(TempFileSuffix) <= maxNameLen {
		return dst + TempFileSuffix
	}
	sum := sha256.Sum256([]byte(base))
	hashTag := "." + hex.EncodeToString(sum[:8])
	budget := max(maxNameLen-len(hashTag)-len(TempFileSuffix), 0)
	return filepath.Join(dir, truncateUTF8Bytes(base, budget)+hashTag+TempFileSuffix)
}

// publishTempPath is the temp file group creates for content it publishes
// at dst by a rename: its tag is a digest of the group's ID and dst, so no
// file the group did not create for that rename has the name by chance.
func publishTempPath(dst, group string) string {
	dst = filepath.Clean(dst)
	sum := sha256.Sum256([]byte(group + "\x00" + dst))
	return tempPathFor(dst + "." + hex.EncodeToString(sum[:8]))
}

// opTempPath is where the op with row id stages a copy for dst: next to
// dst, named for the op, so no other op's cleanup reaches it.
func opTempPath(dst string, id int64) string {
	return tempPathFor(dst + "." + strconv.FormatInt(id, 10))
}

// stampedPath returns path with a timestamp before its extension ext. A
// name that would exceed 255 bytes keeps the timestamp, the extension and a
// hash of the full name, and shortens the rest.
func stampedPath(path, ext string, stamp int64) string {
	dir, base := filepath.Dir(path), filepath.Base(path)
	stem := strings.TrimSuffix(base, ext)
	tail := "." + strconv.FormatInt(stamp, 10) + ext
	if len(stem)+len(tail) <= maxNameLen {
		return filepath.Join(dir, stem+tail)
	}
	sum := sha256.Sum256([]byte(base))
	hashTag := "." + hex.EncodeToString(sum[:8])
	stampTag := "." + strconv.FormatInt(stamp, 10)
	// The hash and timestamp come first; the extension gets what is left,
	// then the stem.
	room := max(maxNameLen-len(hashTag)-len(stampTag), 0)
	ext = truncateUTF8Bytes(ext, room)
	stem = truncateUTF8Bytes(stem, room-len(ext))
	return filepath.Join(dir, stem+hashTag+stampTag+ext)
}

// holdPathFor returns the private hold location for the file at path, unique
// to one op of one group.
func holdPathFor(groupID string, seq int64, path string) string {
	sum := sha256.Sum256([]byte(groupID + "\x00" + strconv.FormatInt(seq, 10)))
	return filepath.Join(filepath.Dir(path), HoldDirPrefix+hex.EncodeToString(sum[:holdDigestBytes]), filepath.Base(path))
}

// IsHoldDir reports whether name matches the journal's hold-directory naming
// convention. A match does not establish that the journal owns it.
func IsHoldDir(name string) bool {
	digest, ok := strings.CutPrefix(name, HoldDirPrefix)
	if !ok || len(digest) != hex.EncodedLen(holdDigestBytes) || digest != strings.ToLower(digest) {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	if n == 0 && len(s) > 0 {
		_, size := utf8.DecodeRuneInString(s)
		if size <= maxBytes {
			return s[:size]
		}
		return ""
	}
	return s[:n]
}
