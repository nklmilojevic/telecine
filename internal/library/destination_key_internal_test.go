package library

import (
	"os"
	"testing"
)

// Each rule keys names apart or together on its own, whatever the host's
// filesystem does.
func TestSpellingRulesKeyNamesByEachRule(t *testing.T) {
	const upper, lower = "/m/Dune", "/m/dune"
	const composed, decomposed = "/m/Am\u00e9lie", "/m/Ame\u0301lie"
	for _, tc := range []struct {
		r                  spellingRules
		caseSame, formSame bool
	}{
		{spellingRules{}, false, false},
		{spellingRules{foldsCase: true}, true, false},
		{spellingRules{foldsForm: true}, false, true},
		{spellingRules{foldsCase: true, foldsForm: true}, true, true},
	} {
		if got := tc.r.key(upper) == tc.r.key(lower); got != tc.caseSame {
			t.Errorf("%+v: Dune and dune share a key: %v, want %v", tc.r, got, tc.caseSame)
		}
		if got := tc.r.key(composed) == tc.r.key(decomposed); got != tc.formSame {
			t.Errorf("%+v: the two forms share a key: %v, want %v", tc.r, got, tc.formSame)
		}
	}
}

// A folder whose rule nothing tells, neither its entries nor a parent on
// its own device, is taken to fold.
func TestAFolderWithNothingToAskByIsTakenToFold(t *testing.T) {
	dir := t.TempDir()
	if !probeFolds(dir+"/missing-parent-device", swapCase) {
		t.Fatal("a folder whose rule nothing tells was taken as case-sensitive")
	}
}

// An empty destination whose own rule folds case keeps that rule, whatever
// its parent does: two names that differ only by case share a key.
func TestAnEmptyFoldingDestinationUnderASensitiveParentFoldsCase(t *testing.T) {
	dir := t.TempDir() + "/folding"
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	old := ownRulesOf
	t.Cleanup(func() { ownRulesOf = old })
	ownRulesOf = func(d string) (spellingRules, bool, bool) {
		if d == dir {
			return spellingRules{foldsCase: true}, true, false
		}
		return spellingRules{}, true, true
	}
	keys := NewDestinationKeys()
	if keys.Key(dir+"/Dune") != keys.Key(dir+"/dune") {
		t.Fatal("Dune and dune have two keys in a folder that folds case")
	}
}

// A name that is not valid UTF-8 has no other spelling a folding
// filesystem would find it by, so it is no evidence of either rule.
func TestANameThatIsNotUTF8TellsNoRule(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/Dune\xff", nil, 0o600); err != nil {
		t.Skipf("the filesystem refuses a malformed name: %v", err)
	}
	for _, respell := range []func(string) string{swapCase, otherForm} {
		if _, ok := sameEntry(dir, "Dune\xff", respell); ok {
			t.Fatal("a malformed name was taken as evidence of a rule")
		}
	}
}

// A folder that folds case folds it fully, as ext4 and f2fs casefolding
// do: names equal under full Unicode case folding, in either
// normalization form and but for default-ignorable code points, share a
// key, and a folder that does not fold keeps them apart.
func TestAFoldingRuleKeysNamesByFullCaseFolding(t *testing.T) {
	pairs := [][2]string{
		{"/m/Stra\u00dfe", "/m/STRASSE"},
		{"/m/Stra\u00dfe", "/m/STRA\u1e9eE"},
		{"/m/\u03a3\u03bf\u03c6\u03b9\u03b1\u03c2", "/m/\u03c3\u03bf\u03c6\u03b9\u03b1\u03c3"},
		{"/m/Am\u00e9lie Stra\u00dfe", "/m/AME\u0301LIE STRASSE"},
		{"/m/Dune", "/m/Du\u200dne"},
	}
	folding := spellingRules{foldsCase: true, foldsForm: true}
	for _, p := range pairs {
		if folding.key(p[0]) != folding.key(p[1]) {
			t.Errorf("%q and %q have two keys in a folder that folds case", p[0], p[1])
		}
		if (spellingRules{}).key(p[0]) == (spellingRules{}).key(p[1]) {
			t.Errorf("%q and %q share a key in a folder that folds nothing", p[0], p[1])
		}
	}
}

// An ext4 folder with the casefold flag names Straße and STRASSE as one
// entry: a batch's keys of the two are one.
func TestACasefoldedDestinationKeysTheSharpSAsItsExpansion(t *testing.T) {
	dir := t.TempDir() + "/casefolded"
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	old := ownRulesOf
	t.Cleanup(func() { ownRulesOf = old })
	ownRulesOf = func(d string) (spellingRules, bool, bool) {
		if d == dir {
			return spellingRules{foldsCase: true, foldsForm: true}, true, true
		}
		return spellingRules{}, true, true
	}
	keys := NewDestinationKeys()
	if keys.Key(dir+"/Stra\u00dfe") != keys.Key(dir+"/STRASSE") {
		t.Fatal("Straße and STRASSE have two keys in a casefolded folder")
	}
}
