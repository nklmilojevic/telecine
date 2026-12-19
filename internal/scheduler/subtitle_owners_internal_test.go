package scheduler

import (
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/subtitle"
)

// The owner index gives every subtitle the videos the subtitle scanner
// gives it to (subtitle.OwnsSidecar), for stems that share prefixes, differ
// in case only, or end where a dot does.
func TestTheSubtitleOwnerIndexAgreesWithTheScanner(t *testing.T) {
	parts := []string{"Show", "show", "S01E01", "s01e01", "S01E02", "1080p", "en", "EN", "forced", "x"}
	rng := rand.New(rand.NewPCG(1, 2))
	name := func(n int) string {
		var b []string
		for range n {
			b = append(b, parts[rng.IntN(len(parts))])
		}
		return strings.Join(b, ".")
	}
	for round := range 2000 {
		var videos []libraryVideo
		for i := range 1 + rng.IntN(6) {
			stem := name(1 + rng.IntN(3))
			videos = append(videos, libraryVideo{path: filepath.Join("/d", stem+"."+string(rune('a'+i))+".mkv"), stem: stem})
		}
		stems := make([]string, len(videos))
		for i, v := range videos {
			stems[i] = v.stem
		}
		ix := indexOwners(videos)
		for range 10 {
			sub := name(1+rng.IntN(5)) + ".srt"
			var want []string
			for _, v := range videos {
				if subtitle.OwnsSidecar(v.stem, strings.TrimSuffix(sub, ".srt"), stems) {
					want = append(want, v.path)
				}
			}
			if got := ix.owners(sub); !slices.Equal(got, want) {
				t.Fatalf("round %d: owners of %q among %v = %v, want %v", round, sub, stems, got, want)
			}
		}
	}
}
