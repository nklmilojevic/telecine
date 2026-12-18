package library_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/library"
	"golang.org/x/text/unicode/norm"
)

// foldsLike reports whether dir finds the entry name by other, as the
// filesystem under it decides.
func foldsLike(t *testing.T, dir, name, other string) bool {
	t.Helper()
	a, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(filepath.Join(dir, other))
	return err == nil && os.SameFile(a, b)
}

// Two spellings that differ only by case are one destination exactly where
// the filesystem folds case, and two where it does not.
func TestDestinationKeysFollowTheFilesystemsCaseRule(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "Existing"), 0o750); err != nil {
		t.Fatal(err)
	}
	folds := foldsLike(t, root, "Existing", "eXISTING")
	same := library.DestinationKey(filepath.Join(root, "Dune")) == library.DestinationKey(filepath.Join(root, "dune"))
	if same != folds {
		t.Fatalf("Dune and dune share a key: %v; the filesystem folds case: %v", same, folds)
	}
	if library.DestinationKey(filepath.Join(root, "Dune")) != library.DestinationKey(filepath.Join(root, "Dune")) {
		t.Fatal("one spelling has two keys")
	}
}

// Composed and decomposed spellings are one destination where the
// filesystem does not tell normalization forms apart, and two where it
// does.
func TestDestinationKeysFollowTheFilesystemsNormalizationRule(t *testing.T) {
	root := t.TempDir()
	composed := norm.NFC.String("Amélie")
	decomposed := norm.NFD.String("Amélie")
	if err := os.Mkdir(filepath.Join(root, composed), 0o750); err != nil {
		t.Fatal(err)
	}
	folds := foldsLike(t, root, composed, decomposed)
	same := library.DestinationKey(filepath.Join(root, "x", composed)) == library.DestinationKey(filepath.Join(root, "x", decomposed))
	if same != folds {
		t.Fatalf("the two forms share a key: %v; the filesystem folds them: %v", same, folds)
	}
}
