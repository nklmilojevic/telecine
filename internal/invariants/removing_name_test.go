package invariants

import "testing"

// The private folder a blackhole removal deletes entries from
// (download/blackhole_remove.go) is a generated name: one a crash, or an
// entry it had to keep, leaves behind is reported, and only that spelling.
func TestABlackholeRemovalsPrivateFolderIsATransientName(t *testing.T) {
	for name, want := range map[string]bool{
		".telecine-removing-0123456789abcdef": true,
		".telecine-removing-0123456789abcde":  false,
		".telecine-removing-0123456789ABCDEF": false,
		"telecine-removing-0123456789abcdef":  false,
	} {
		if got := IsTransientName(name); got != want {
			t.Errorf("IsTransientName(%q) = %v, want %v", name, got, want)
		}
	}
}
