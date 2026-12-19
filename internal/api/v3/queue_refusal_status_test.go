package v3

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/nklmilojevic/telecine/internal/download"
)

// A removal the client refused for an item it keeps is a conflict, whether
// its watch folder overlaps the library or the item is not ready.
func TestARefusedQueueRemovalIsAConflict(t *testing.T) {
	for _, err := range []error{download.ErrWatchFolderInLibrary, download.ErrItemNotReady} {
		if got := removalErrorStatus(fmt.Errorf("remove: %w", err)); got != http.StatusConflict {
			t.Errorf("%v: status %d, want %d", err, got, http.StatusConflict)
		}
	}
	if got := removalErrorStatus(download.ErrNotFound); got != http.StatusInternalServerError {
		t.Errorf("an unrefused failure: status %d, want %d", got, http.StatusInternalServerError)
	}
}
