package importer

import (
	"os"
	"testing"
)

// A moved subtitle the old code removed, whose name a later download reused,
// leaves nothing to clean up: the list is converted and the new file stays.
func TestStartupRetiresALegacySourceRemovalWhoseNameALaterDownloadReused(t *testing.T) {
	e := newLegacyEnv(t)
	season := "tv/Severance/Season 1/"
	video := e.write(season+"Severance - S01E01.mkv", "episode")
	e.catalogEpisode(video)
	subtitle := e.write(season+"Severance - S01E01.en.srt", "english")
	source := e.write("downloads/S/episode.en.srt", "english")
	a := e.action(pendingCleanupKindSource, source, subtitle)
	a.IsSidecar = true
	// The old code unlinked the moved subtitle and removed its hold; a new
	// download wrote another subtitle at the same name.
	if err := os.WriteFile(source, []byte("a newer english"), 0o644); err != nil {
		t.Fatal(err)
	}
	key := seriesPendingCleanupKey(1)
	e.save(key, a)
	e.finished(e.startup(""), key, nil, subtitle, source)
	if got, err := os.ReadFile(source); err != nil || string(got) != "a newer english" {
		t.Fatalf("the reused name holds %q, %v", got, err)
	}
}
