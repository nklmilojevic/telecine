package library

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// DestinationKeys keys the folders a batch of moves would make, equal for
// two paths exactly when the filesystem each is made on names them as one
// folder: spelled alike, or alike but for case where that filesystem folds
// case, or for Unicode normalization where it does not tell normalization
// forms apart. Those rules are learnt once per destination folder, from
// the nearest existing folder above the path, by asking it for the other
// spelling of a name it holds. A rule it cannot learn is taken as the
// folding one, which at worst refuses two names that differ only by case
// or normalization, before anything moves.
type DestinationKeys struct {
	rules map[string]spellingRules
}

type spellingRules struct{ foldsCase, foldsForm bool }

// NewDestinationKeys returns keys for one batch of moves.
func NewDestinationKeys() *DestinationKeys {
	return &DestinationKeys{rules: map[string]spellingRules{}}
}

// Key returns the key of the folder path names.
func (k *DestinationKeys) Key(path string) string {
	path = filepath.Clean(path)
	dir := nearestFolder(filepath.Dir(path))
	r, ok := k.rules[dir]
	if !ok {
		var caseKnown, formKnown bool
		r, caseKnown, formKnown = ownRulesOf(dir)
		if !caseKnown {
			r.foldsCase = probeFolds(dir, swapCase)
		}
		if !formKnown {
			r.foldsForm = probeFolds(dir, otherForm)
		}
		k.rules[dir] = r
	}
	return r.key(path)
}

// ownRulesOf returns the rules dir's filesystem states for dir itself, and
// which of them it states. Tests replace it.
var ownRulesOf = ownRules

// key folds case fully, as ext4, f2fs and APFS do: Straße and STRASSE
// are one name. A folding filesystem may also skip default-ignorable code
// points, as Linux casefolding does, so they are dropped too: a key that
// joins two names only refuses a batch.
func (r spellingRules) key(path string) string {
	if r.foldsForm {
		path = norm.NFD.String(path)
	}
	if r.foldsCase {
		path = strings.Map(dropIgnorable, cases.Fold().String(path))
	}
	if r.foldsForm {
		path = norm.NFC.String(path)
	}
	return path
}

// dropIgnorable drops a default-ignorable code point, as Unicode's derived
// property names them: format characters, variation selectors and the
// other code points it lists.
func dropIgnorable(r rune) rune {
	if unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
		return -1
	}
	return r
}

func nearestFolder(dir string) string {
	for {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
		if filepath.Dir(dir) == dir {
			return dir
		}
		dir = filepath.Dir(dir)
	}
}

// probeFolds reports whether dir names an entry it holds by the other
// spelling respell gives. A dir with no such entry is asked about its own
// name in its parent only where the filesystem keeps one rule for all of a
// device, and both are on one device: a mount may follow other rules, and
// a Linux filesystem may fold case in one folder and not its parent.
// Folding is assumed when nothing tells.
func probeFolds(dir string, respell func(string) string) bool {
	if folds, known := probeEntries(dir, respell); known {
		return folds
	}
	parent := filepath.Dir(dir)
	if parentSharesRules && parent != dir && sameDevice(dir, parent) {
		if folds, known := sameEntry(parent, filepath.Base(dir), respell); known {
			return folds
		}
	}
	return true
}

// probeEntries asks dir about the first of its entries that has another
// spelling, reading it a few entries at a time.
func probeEntries(dir string, respell func(string) string) (folds, known bool) {
	f, err := os.Open(dir)
	if err != nil {
		return false, false
	}
	defer func() { _ = f.Close() }()
	for {
		entries, err := f.ReadDir(64)
		for _, e := range entries {
			if same, ok := sameEntry(dir, e.Name(), respell); ok {
				return same, true
			}
		}
		if err != nil {
			// The end of dir, or a failure reading it: nothing tells.
			return false, false
		}
	}
}

func sameDevice(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	as, aok := ai.Sys().(*syscall.Stat_t)
	bs, bok := bi.Sys().(*syscall.Stat_t)
	return aok && bok && as.Dev == bs.Dev
}

// sameEntry reports whether the entry name of dir is also found by its
// other spelling, and whether name has one to ask by.
func sameEntry(dir, name string, respell func(string) string) (same, ok bool) {
	if !utf8.ValidString(name) {
		// A filesystem that folds case treats such a name as bytes, which
		// no other spelling of it can find: it tells nothing.
		return false, false
	}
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
