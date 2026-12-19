package download

import (
	"bufio"
	"bytes"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// mountEntry is one mount as the system lists it: its ID and the ID of the
// mount it is attached to, the filesystem's device, the folder of that
// filesystem it shows, and where it shows it.
type mountEntry struct {
	id, parent       string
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
// mount point, then options. Fields are separated by ASCII spaces only:
// the kernel escapes those, tabs, newlines and backslashes in a path, and
// leaves any other character, a no-break space too, as it is.
func parseMountInfo(b []byte) ([]mountEntry, error) {
	var out []mountEntry
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		f := strings.FieldsFunc(sc.Text(), func(r rune) bool { return r == ' ' })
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
		out = append(out, mountEntry{id: f[0], parent: f[1], dev: f[2], root: root, point: point})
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

// showing is the mount through which p is reached: from the root mount
// (one whose parent is not listed, or is itself, as a namespace's root),
// each step goes to the mount attached to the current one that p lies
// in, the one nearest the current mount where several do. A mount
// attached below another child of the same mount was there first and is
// hidden by it, and one over its parent's own point hides the rest of its
// parent; the order of the lines decides nothing. None where no mount is
// known.
func showing(mounts []mountEntry, p string) (mountEntry, bool) {
	ids := make(map[string]bool, len(mounts))
	for _, m := range mounts {
		ids[m.id] = true
	}
	cur := -1
	for i, m := range mounts {
		if (!ids[m.parent] || m.parent == m.id) && within(p, m.point) && (cur < 0 || len(m.point) <= len(mounts[cur].point)) {
			cur = i
		}
	}
	if cur < 0 {
		return mountEntry{}, false
	}
	for range mounts {
		next := -1
		for i, m := range mounts {
			if i == cur || m.parent != mounts[cur].id || !within(p, m.point) {
				continue
			}
			if next < 0 || len(m.point) < len(mounts[next].point) {
				next = i
			}
		}
		if next < 0 {
			break
		}
		cur = next
	}
	return mounts[cur], true
}

// originOf is the folder of its filesystem that the mount showing p shows
// there. Mounts that show p through none cannot say where it comes from:
// that is an error, not a path apart.
func originOf(mounts []mountEntry, p string) (origin, error) {
	m, ok := showing(mounts, p)
	if !ok {
		return origin{}, fmt.Errorf("no mount the system lists shows %q", p)
	}
	rel, err := filepath.Rel(m.point, p)
	if err != nil {
		return origin{}, err
	}
	return origin{dev: m.dev, path: filepath.Join(m.root, rel)}, nil
}

// mountsBelow are the mounts at or below p that a path reaches, each
// showing its root there: the hidden ones are left out.
func mountsBelow(mounts []mountEntry, p string) []origin {
	var out []origin
	for _, m := range mounts {
		if !within(m.point, p) {
			continue
		}
		if top, ok := showing(mounts, m.point); ok && top.id == m.id {
			out = append(out, origin{dev: m.dev, path: m.root})
		}
	}
	return out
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
		o, err := originOf(mounts, filepath.Clean(p))
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	if target != "" {
		out = append(out, mountsBelow(mounts, target)...)
	}
	return out, nil
}

// sharesOrigin reports whether a library path, or a mount below it, as
// its filesystem names it, is, holds or lies inside what a removal
// deletes: two mounts of one filesystem can show the same folder under
// unrelated paths.
func (in *inspection) sharesOrigin(forms []string, removed []origin) (bool, error) {
	if len(removed) == 0 {
		return false, nil
	}
	mounts, err := in.mountsOnce()
	if err != nil {
		return false, err
	}
	for _, f := range forms {
		f = filepath.Clean(f)
		o, err := originOf(mounts, f)
		if err != nil {
			return false, err
		}
		library := append(mountsBelow(mounts, f), o)
		for _, o := range library {
			for _, r := range removed {
				if r.dev == o.dev && (within(r.path, o.path) || within(o.path, r.path)) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
