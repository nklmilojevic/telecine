package fsjournal

import "testing"

func TestKeptModeRefusesOnlyAModeThatGivesMoreAccess(t *testing.T) {
	for _, c := range []struct {
		got, want uint32
		ok        bool
	}{
		{0o2750, 0o2750, true},
		// A setgid bit the kernel declines, or permissions a filesystem
		// keeps narrower, give no one more access.
		{0o750, 0o2750, true},
		{0o755, 0o775, true},
		// Extra permission bits, or a lost sticky bit, let others read,
		// write or remove what the requested mode kept from them.
		{0o777, 0o755, false},
		{0o777, 0o1777, false},
		{0o770, 0o1770, false},
	} {
		if err := keptMode(c.got, c.want); (err == nil) != c.ok {
			t.Errorf("keptMode(%o, %o) = %v, want ok %v", c.got, c.want, err, c.ok)
		}
	}
}
