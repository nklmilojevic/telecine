package scheduler

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
)

// A move that replaces a subtitle copies it when the source cannot take
// another link, so the free-space check charges its bytes even on one
// filesystem.
func TestTVFreeSpaceChargesASubtitleMoveThatReplacesOneOnTheSameFilesystem(t *testing.T) {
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
	check := func() error {
		return svc.validateTVImportFreeSpace(series, series.Path, tvMediaManagementSettings{}, importer.TransferModeMove, domain.ProtocolUsenet, true, cands)
	}
	if err := check(); err != nil {
		t.Fatalf("a new subtitle moved on one filesystem needs no space: %v", err)
	}
	if err := os.WriteFile(subDest, []byte("old subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := check(); !errors.Is(err, ErrInsufficientDiskSpace) {
		t.Fatalf("replacing subtitle with too little space for its copy: %v", err)
	}
	available = 6 << 20
	if err := check(); err != nil {
		t.Fatalf("replacing subtitle with room for its copy: %v", err)
	}
}
