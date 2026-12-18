package library

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// DestinationKey returns a key for the folder path names, equal for two
// paths exactly when the filesystem path is to be made on names them as
// one folder: spelled alike, or alike but for case where that filesystem
// folds case, or for Unicode normalization where it does not tell
// normalization forms apart. Those rules are learnt from the nearest
// existing folder above path, by asking it for the other spelling of a
// name it holds. A rule it cannot learn is taken as the strict one for
// case, which at worst lets two moves pass that collide when made, and the
// folding one for normalization, which at worst refuses two names no user
// tells apart.
func DestinationKey(path string) string {
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	for {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			break
		}
		if filepath.Dir(dir) == dir {
			break
		}
		dir = filepath.Dir(dir)
	}
	key := path
	if folds, known := probeSpelling(dir, swapCase); known && folds {
		key = strings.ToLower(key)
	}
	if folds, known := probeSpelling(dir, otherForm); !known || folds {
		key = norm.NFC.String(key)
	}
	return key
}

// probeSpelling reports whether dir, or failing that its parent, names an
// entry it holds by the other spelling respell gives, and whether any of
// its names had another spelling to ask by.
func probeSpelling(dir string, respell func(string) string) (folds, known bool) {
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, e := range entries {
			if f, ok := sameEntry(dir, e.Name(), respell); ok {
				return f, true
			}
		}
	}
	if parent := filepath.Dir(dir); parent != dir {
		return sameEntry(parent, filepath.Base(dir), respell)
	}
	return false, false
}

// sameEntry reports whether the entry name of dir is also found by its
// other spelling, and whether name has one.
func sameEntry(dir, name string, respell func(string) string) (same, ok bool) {
	other := respell(name)
	if other == name {
		return false, false
	}
	a, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		return false, false
	}
	b, err := os.Lstat(filepath.Join(dir, other))
	if err != nil {
		return false, os.IsNotExist(err)
	}
	return os.SameFile(a, b), true
}

func swapCase(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsUpper(r):
			r = unicode.ToLower(r)
		case unicode.IsLower(r):
			r = unicode.ToUpper(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// otherForm returns name in the normalization form it is not in, or name
// when both forms are the same.
func otherForm(name string) string {
	if !utf8.ValidString(name) {
		return name
	}
	if nfd := norm.NFD.String(name); nfd != name {
		return nfd
	}
	return norm.NFC.String(name)
}
