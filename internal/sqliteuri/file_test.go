package sqliteuri

import (
	"net/url"
	"testing"
)

func TestFileKeepsDriveLookingPathsRelative(t *testing.T) {
	q := url.Values{"mode": {"rw"}}
	for path, want := range map[string]string{
		"C:foo.db":               "file:C:foo.db?mode=rw",
		"a:/scratch/prowlarr.db": "file:a:/scratch/prowlarr.db?mode=rw",
	} {
		if got := File(path, q); got != want {
			t.Errorf("File(%q) = %q, want %q", path, got, want)
		}
	}
}
