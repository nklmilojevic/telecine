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

//   - validateTVImportFreeSpace charges copied sidecar bytes alongside video bytes.
//   - validateTVImportFreeSpace groups destinations by shared backing capacity (isSameCapacityFilesystem)
//     even when bind mounts report distinct rename/link filesystems (isSameFilesystem == false).
func TestTVImportFreeSpaceChargesSidecarsAndSharesCapacityAcrossBindMounts(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := openR10TestStore(t, tmp)
	dlDir := filepath.Join(tmp, "dl")
	seriesDir := filepath.Join(tmp, "tv", "Severance")
	s1Dir := filepath.Join(seriesDir, "Season 01")
	s2Dir := filepath.Join(seriesDir, "Season 02")
	for _, d := range []string{dlDir, s1Dir, s2Dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Everything is on one filesystem, so the video's move copies nothing,
	// but its sidecar, moved with it as the importer plans, is charged its
	// 5 MiB: the check never asks a sidecar's filesystem, since any link or
	// move may fall back to a copy.
	vidSrc := filepath.Join(dlDir, "Severance.S01E01.mkv")
	subSrc := filepath.Join(dlDir, "Severance.S01E01.en.srt")
	if err := os.WriteFile(vidSrc, make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	const sidecarBytes = 5 * 1024 * 1024
	if err := os.WriteFile(subSrc, make([]byte, sidecarBytes), 0o644); err != nil {
		t.Fatal(err)
	}

	var availBytes int64 = 4 * 1024 * 1024 // Less than 5 MiB sidecar!
	svc, err := NewService(
		ServiceConfig{Store: st},
		WithFreeSpaceProvider(func(string) (int64, error) { return availBytes, nil }),
		WithSameFilesystemProvider(func(a, b string) (bool, error) { return true, nil }),
	)
	if err != nil {
		t.Fatal(err)
	}

	series := domain.Series{ID: 1, Title: "Severance", Path: seriesDir, RootFolderPath: filepath.Join(tmp, "tv"), SeasonFolder: true}
	tvMM := tvMediaManagementSettings{minimumFreeSpaceWhenImporting: 0}
	ep1 := domain.Episode{ID: 101, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot"}
	cands := []importer.EpisodeCandidateAssessment{
		{
			SourcePath:      vidSrc,
			DestinationPath: filepath.Join(s1Dir, "Severance - S01E01 - Pilot.mkv"),
			Episodes:        []domain.Episode{ep1},
			EpisodeFile:     domain.EpisodeFile{Size: 1024},
			Sidecars: []importer.EpisodeSidecarIntent{{
				Source:      subSrc,
				Destination: filepath.Join(s1Dir, "Severance - S01E01 - Pilot.en.srt"),
				Mode:        importer.TransferModeMove,
			}},
		},
	}
	if err := svc.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeMove, domain.ProtocolUsenet, true, cands); !errors.Is(err, ErrInsufficientDiskSpace) {
		t.Fatalf("expected ErrInsufficientDiskSpace when copied sidecar exceeds free space, got %v", err)
	}
	availBytes = 6 * 1024 * 1024
	if err := svc.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeMove, domain.ProtocolUsenet, true, cands); err != nil {
		t.Fatalf("expected free-space check to pass with 6 MiB available for 5 MiB sidecar, got %v", err)
	}
	oversizedReserve := tvMediaManagementSettings{minimumFreeSpaceWhenImporting: 1 << 43}
	if err := svc.validateTVImportFreeSpace(series, seriesDir, oversizedReserve, importer.TransferModeMove, domain.ProtocolUsenet, true, cands); !errors.Is(err, ErrInsufficientDiskSpace) {
		t.Fatalf("reserve outside the byte range should refuse import: %v", err)
	}

	// Separate bind mounts for Season 01 & Season 02 share one backing disk capacity pool.
	// sameFilesystemProvider returns false (distinct mounts -> copy required), while
	// sameCapacityProvider returns true (same backing device -> bytes must be aggregated!).
	vid1 := filepath.Join(dlDir, "ep1.mkv")
	vid2 := filepath.Join(dlDir, "ep2.mkv")
	const epSize = 4 * 1024 * 1024
	if err := os.WriteFile(vid1, make([]byte, 16), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vid2, make([]byte, 16), 0o644); err != nil {
		t.Fatal(err)
	}
	availBytes = 6 * 1024 * 1024 // Fits 1 episode (4 MiB), does NOT fit 2 combined (8 MiB)!
	svcBind, err := NewService(
		ServiceConfig{Store: st},
		WithFreeSpaceProvider(func(string) (int64, error) { return availBytes, nil }),
		WithSameFilesystemProvider(func(a, b string) (bool, error) { return false, nil }),
		WithSameCapacityProvider(func(a, b string) (bool, error) {
			if (a != s1Dir || b != s2Dir) && (a != s2Dir || b != s1Dir) {
				t.Fatalf("capacity comparison = (%q, %q), want %q and %q in either order", a, b, s1Dir, s2Dir)
			}
			return true, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	ep2 := domain.Episode{ID: 102, SeriesID: 1, SeasonNumber: 2, EpisodeNumber: 1, Title: "Hello"}
	bindCands := []importer.EpisodeCandidateAssessment{
		{SourcePath: vid1, DestinationPath: filepath.Join(s1Dir, "Severance - S01E01 - Pilot.mkv"), Episodes: []domain.Episode{ep1}, EpisodeFile: domain.EpisodeFile{Size: epSize}},
		{SourcePath: vid2, DestinationPath: filepath.Join(s2Dir, "Severance - S02E01 - Hello.mkv"), Episodes: []domain.Episode{ep2}, EpisodeFile: domain.EpisodeFile{Size: epSize}},
	}
	if err := svcBind.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeHardlink, domain.ProtocolTorrent, false, bindCands); !errors.Is(err, ErrInsufficientDiskSpace) {
		t.Fatalf("expected ErrInsufficientDiskSpace when bind-mounted seasons share backing pool (8 MiB > 6 MiB), got %v", err)
	}
	svcBind.sameCapacityProvider = func(_, _ string) (bool, error) { return false, nil }
	if err := svcBind.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeHardlink, domain.ProtocolTorrent, false, bindCands); err != nil {
		t.Fatalf("imports with known separate capacity should fit: %v", err)
	}
	svcBind.sameCapacityProvider = func(_, _ string) (bool, error) { return false, errors.New("capacity identity unavailable") }
	const combined = 2 * epSize
	for _, shortPath := range []string{"", s1Dir, s2Dir} {
		svcBind.freeSpaceProvider = func(path string) (int64, error) {
			if path == shortPath {
				return combined - 1, nil
			}
			return combined, nil
		}
		err := svcBind.validateTVImportFreeSpace(series, seriesDir, tvMM, importer.TransferModeHardlink, domain.ProtocolTorrent, false, bindCands)
		if shortPath == "" && err != nil || shortPath != "" && !errors.Is(err, ErrInsufficientDiskSpace) {
			t.Fatalf("unknown capacity with shortfall at %q: %v", shortPath, err)
		}
	}
}

// A subtitle already hard-linked to its destination is not placed again,
// so it needs no copy space.
func TestTVFreeSpaceDoesNotChargeASubtitleAlreadyLinkedToItsDestination(t *testing.T) {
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
	for path, size := range map[string]int{vidSrc: 1024, subSrc: 5 << 20} {
		if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(subSrc, subDest); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(ServiceConfig{Store: st},
		WithFreeSpaceProvider(func(string) (int64, error) { return 4 << 20, nil }),
		WithSameFilesystemProvider(func(string, string) (bool, error) { return true, nil }))
	if err != nil {
		t.Fatal(err)
	}
	series := domain.Series{ID: 1, Title: "Severance", Path: filepath.Dir(seasonDir), RootFolderPath: filepath.Join(tmp, "tv"), SeasonFolder: true}
	for _, mode := range []importer.TransferMode{importer.TransferModeMove, importer.TransferModeHardlink} {
		cands := []importer.EpisodeCandidateAssessment{{
			SourcePath: vidSrc, DestinationPath: filepath.Join(seasonDir, "Severance - S01E01 - Pilot.mkv"),
			Episodes:    []domain.Episode{{ID: 101, SeriesID: 1, SeasonNumber: 1, EpisodeNumber: 1}},
			EpisodeFile: domain.EpisodeFile{Size: 1024},
			Sidecars:    []importer.EpisodeSidecarIntent{{Source: subSrc, Destination: subDest, Mode: mode}},
		}}
		if err := svc.validateTVImportFreeSpace(series, series.Path, tvMediaManagementSettings{}, mode, domain.ProtocolUsenet, mode == importer.TransferModeMove, cands); err != nil {
			t.Fatalf("%s: a subtitle already linked to its destination was charged: %v", mode, err)
		}
	}
}
