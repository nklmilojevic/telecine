package download

import (
	"bufio"
	"bytes"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// mountEntry is one mount as the system lists it: the filesystem's device,
// the folder of that filesystem it shows, and where it shows it.
type mountEntry struct {
	dev, root, point string
}

// origin is a folder as its filesystem names it, whichever mount shows it.
type origin struct {
	dev, path string
}

// readMountInfo reads the mounts the process sees, in mountinfo format, or
// nothing where the system does not say.
var readMountInfo = systemMountInfo

// parseMountInfo reads mountinfo lines: ID, parent ID, major:minor, root,
// mount point, then options.
func parseMountInfo(b []byte) ([]mountEntry, error) {
	var out []mountEntry
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		if len(f) < 5 {
			return nil, fmt.Errorf("mountinfo line %q has too few fields", sc.Text())
		}
		root, err := unescapeMount(f[3])
		if err != nil {
			return nil, err
		}
		point, err := unescapeMount(f[4])
		if err != nil {
			return nil, err
		}
		out = append(out, mountEntry{dev: f[2], root: root, point: point})
	}
	return out, sc.Err()
}

// unescapeMount undoes mountinfo's octal escapes (\040 for a space).
func unescapeMount(s string) (string, error) {
	if !strings.Contains(s, `\`) {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			n, err := strconv.ParseUint(s[i+1:i+4], 8, 8)
			if err != nil {
				return "", fmt.Errorf("mountinfo path %q: %w", s, err)
			}
			b.WriteByte(byte(n))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String(), nil
}

// mountsOnce reads the mounts once per inspection.
func (in *inspection) mountsOnce() ([]mountEntry, error) {
	if !in.mounted {
		in.mounted = true
		b, err := readMountInfo()
		if err == nil {
			in.mounts, err = parseMountInfo(b)
		}
		in.mountErr = err
	}
	return in.mounts, in.mountErr
}

// originOf is the folder of its filesystem that the mount showing p, the
// last one mounted over it, shows there. None where no mount is known.
func originOf(mounts []mountEntry, p string) (origin, bool) {
	best := -1
	for i, m := range mounts {
		if within(p, m.point) && (best < 0 || len(m.point) >= len(mounts[best].point)) {
			best = i
		}
	}
	if best < 0 {
		return origin{}, false
	}
	m := mounts[best]
	rel, err := filepath.Rel(m.point, p)
	if err != nil {
		return origin{}, false
	}
	return origin{dev: m.dev, path: filepath.Join(m.root, rel)}, true
}

// removedOrigins are, as their filesystems name them, the watch folder,
// the item a removal deletes, and every mount inside the item, which the
// removal deletes through.
func (in *inspection) removedOrigins(watchForms []string, target string) ([]origin, error) {
	mounts, err := in.mountsOnce()
	if err != nil || len(mounts) == 0 {
		return nil, err
	}
	var out []origin
	paths := watchForms
	if target != "" {
		paths = append(append([]string(nil), watchForms...), target)
	}
	for _, p := range paths {
		if o, ok := originOf(mounts, filepath.Clean(p)); ok {
			out = append(out, o)
		}
	}
	if target != "" {
		for _, m := range mounts {
			if within(m.point, target) {
				out = append(out, origin{dev: m.dev, path: m.root})
			}
		}
	}
	return out, nil
}

// sharesOrigin reports whether a library path, as its filesystem names
// it, is, holds or lies inside what a removal deletes: two mounts of one
// filesystem can show the same folder under unrelated paths.
func (in *inspection) sharesOrigin(forms []string, removed []origin) (bool, error) {
	if len(removed) == 0 {
		return false, nil
	}
	mounts, err := in.mountsOnce()
	if err != nil {
		return false, err
	}
	for _, f := range forms {
		o, ok := originOf(mounts, filepath.Clean(f))
		if !ok {
			continue
		}
		for _, r := range removed {
			if r.dev == o.dev && (within(r.path, o.path) || within(o.path, r.path)) {
				return true, nil
			}
		}
	}
	return false, nil
}
