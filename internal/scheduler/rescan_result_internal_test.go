package scheduler

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/importer"
)

// A rescan that skipped a target and went on to the end says how many it
// rescanned and why not all, without claiming it stopped.
func TestARescanThatSkippedATargetDoesNotClaimItStopped(t *testing.T) {
	skipped := rescanOutcome([]error{fmt.Errorf("movie 1: %w", importer.ErrLegacyCleanupPending)}, nil)
	_, err := rescanResult(1, "movie(s)", skipped)
	if err == nil || !strings.Contains(err.Error(), "rescanned 1 movie(s); not all were rescanned") || strings.Contains(err.Error(), "stopping") {
		t.Fatalf("rescan result = %v; want the count and that not all were rescanned, without an early stop", err)
	}
	if !errors.Is(err, importer.ErrLegacyCleanupPending) {
		t.Fatalf("rescan result = %v; want the skip's reason", err)
	}
}
