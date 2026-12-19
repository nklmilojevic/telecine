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
