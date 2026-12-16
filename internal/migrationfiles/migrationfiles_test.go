package migrationfiles_test

import (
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
