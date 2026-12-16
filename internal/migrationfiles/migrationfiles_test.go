package migrationfiles_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
)

// Titles and paths come from the source catalog. The text report escapes
// them, so a newline or terminal escape in one cannot forge report lines or
// change the terminal while the user reviews what to skip.
func TestFormatTextEscapesSourceControlledText(t *testing.T) {
	text := migrationfiles.FormatText([]migrationfiles.MissingFile{{
		Title: "Evil\x1b[2J", Path: "/tv/a.mkv\n  - forged: /tv/b.mkv", Cause: "not found",
	}})
	body := strings.SplitN(text, "\n", 2)[1]
	if strings.ContainsRune(text, '\x1b') || strings.Count(body, "\n") != 1 {
		t.Fatalf("report emits source control characters literally:\n%s", text)
	}
	if !strings.Contains(text, `\x1b`) || !strings.Contains(text, `\n`) {
		t.Fatalf("report does not show the escapes:\n%s", text)
	}
}

// A confirmation names the source rows the user reviewed: a source that
// replaced a missing file's row since, at the same path, needs a new
// preview.
func TestAConfirmationIsBoundToTheSourceRowsNotJustThePaths(t *testing.T) {
	reviewed := []migrationfiles.MissingFile{
		{Path: "/tv/S/e1.mkv", SourceParentID: 1, SourceFileID: 10},
		{Path: "/tv/S/e2.mkv", SourceParentID: 1, SourceFileID: 11},
	}
	fp := migrationfiles.Fingerprint(reviewed)
	reordered := []migrationfiles.MissingFile{reviewed[1], reviewed[0]}
	if err := migrationfiles.Confirmed(reordered, true, fp); err != nil {
		t.Fatalf("the same rows in another order: %v", err)
	}
	replaced := []migrationfiles.MissingFile{reviewed[0], {Path: "/tv/S/e2.mkv", SourceParentID: 1, SourceFileID: 12}}
	if err := migrationfiles.Confirmed(replaced, true, fp); !errors.Is(err, migrationfiles.ErrChangedSincePreview) {
		t.Fatalf("a replaced row at the same path: %v, want migrationfiles.ErrChangedSincePreview", err)
	}
	moved := []migrationfiles.MissingFile{reviewed[0], {Path: "/tv/S/e2.mkv", SourceParentID: 2, SourceFileID: 11}}
	if migrationfiles.Fingerprint(moved) == fp {
		t.Fatal("a row of another parent at the same path has the same fingerprint")
	}
}
