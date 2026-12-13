package scheduler

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// A subtitle linked or moved into the library is copied when its source
// cannot take another link, so the free-space check charges its bytes even
// on one filesystem, whether or not it replaces a subtitle.
func TestTVFreeSpaceChargesASubtitleLinkedOrMovedOnTheSameFilesystem(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := openR10TestStore(t, tmp)
	dlDir, seasonDir := filepath.Join(tmp, "dl"), filepath.Join(tmp, "tv", "Severance", "Season 01")
	for _, d := range []string{dlDir, seasonDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	vidSrc, subSrc := filepath.Join(dlDir, "Severance.S01E01.mkv"), filepath.Join(dlDir, "Severance.S01E01.en.srt")
	subDest := filepath.Join(seasonDir, "Severance - S01E01 - Pilot.en.srt")
	const subtitleBytes = 5 << 20
	for path, size := range map[string]int{vidSrc: 1024, subSrc: subtitleBytes} {
		if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	available := int64(4 << 20)
	svc, err := NewService(ServiceConfig{Store: st},
		WithFreeSpaceProvider(func(string) (int64, error) { return available, nil }),
		WithSameFilesystemProvider(func(string, string) (bool, error) { return true, nil }))
	if err != nil {
		t.Fatal(err)
	}
	series := domain.Series{ID: 1, Title: "Severance", Path: filepath.Dir(seasonDir), RootFolderPath: filepath.Join(tmp, "tv"), SeasonFolder: true}
	cands := []importer.EpisodeCandidateAssessment{{
		SourcePath: vidSrc, DestinationPath: filepath.Join(seasonDir, "Severance - S01E01 - Pilot.mkv"),
		Episodes:    []domain.Episode{{ID: 101, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1}},
		EpisodeFile: domain.EpisodeFile{Size: 1024},
		Sidecars:    []importer.EpisodeSidecarIntent{{Source: subSrc, Destination: subDest, Mode: importer.TransferModeMove}},
	}}
	for _, mode := range []importer.TransferMode{importer.TransferModeMove, importer.TransferModeHardlink} {
		cands[0].Sidecars[0].Mode = mode
		check := func() error {
			return svc.validateTVImportFreeSpace(series, series.Path, tvMediaManagementSettings{}, mode, domain.ProtocolUsenet, mode == importer.TransferModeMove, cands)
		}
		for _, replaces := range []bool{false, true} {
			if err := os.Remove(subDest); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if replaces {
				if err := os.WriteFile(subDest, []byte("old subtitle"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			available = 4 << 20
			if err := check(); !errors.Is(err, ErrInsufficientDiskSpace) {
				t.Fatalf("%s, replacing=%v, too little space for the subtitle's copy: %v", mode, replaces, err)
			}
			available = 6 << 20
			if err := check(); err != nil {
				t.Fatalf("%s, replacing=%v, room for the subtitle's copy: %v", mode, replaces, err)
			}
		}
	}
}
