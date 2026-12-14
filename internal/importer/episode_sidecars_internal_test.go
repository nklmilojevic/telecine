package importer

import (
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/organizer"
)

// A subtitle is installed beside a video that kept its own name only when
// its name fits both the organizer's name and full path limits.
func TestSidecarsThatDoNotFitBesideAVideoAreLeft(t *testing.T) {
	short, long := sidecarMatch{source: "/dl/a.srt", tail: ".srt"}, sidecarMatch{source: "/dl/a.en.srt", tail: ".en.srt"}
	deep := "/tv"
	for len(deep) < organizer.MaxFilePathBytes-200 {
		deep += "/" + strings.Repeat("d", 100)
	}
	for _, tc := range []struct {
		name, video string
	}{
		{name: "name limit", video: "/tv/Show/Season 1/" + strings.Repeat("n", organizer.MaxFileNameBytes-len(".mkv")) + ".mkv"},
		{name: "path limit", video: deep + "/" + strings.Repeat("n", organizer.MaxFilePathBytes-len(deep)-len("/.mkv")) + ".mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fit, unfit := fitSidecars(tc.video, ".mkv", []sidecarMatch{short, long})
			if len(fit) != 1 || fit[0] != short || len(unfit) != 1 || unfit[0] != long {
				t.Fatalf("fit = %v, unfit = %v; want only %q to fit", fit, unfit, short.tail)
			}
		})
	}
}
