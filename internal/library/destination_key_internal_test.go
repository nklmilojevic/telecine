package library

import "testing"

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
