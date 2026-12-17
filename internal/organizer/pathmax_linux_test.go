package organizer_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
)

func TestTheLongestBuiltPathIsOneTheKernelAccepts(t *testing.T) {
	var b strings.Builder
	for b.Len() < organizer.MaxFilePathBytes {
		part := "/" + strings.Repeat("a", min(200, organizer.MaxFilePathBytes-b.Len()-1))
		if b.Len()+len(part) > organizer.MaxFilePathBytes || len(part) == 1 {
			break
		}
		b.WriteString(part)
	}
	path := b.String()
	if len(path) != organizer.MaxFilePathBytes {
		t.Fatalf("built a %d-byte path, want %d", len(path), organizer.MaxFilePathBytes)
	}
	if _, err := os.Lstat(path); errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("a %d-byte path is too long for the kernel: %v", len(path), err)
	}
	if _, err := os.Lstat(path + "a"); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("a %d-byte path = %v, want ENAMETOOLONG: the budget is not at the limit", len(path)+1, err)
	}
}

func TestTheTVBuilderKeepsAPathTheKernelAccepts(t *testing.T) {
	cfg := domain.DefaultTVNamingConfig()
	cfg.RenameEpisodes = true
	cfg.StandardEpisodeFormat = "{Series Title} - S{season:00}E{episode:00} - {Episode Title}"
	const season, room = "/Season 01", 150
	// A series folder deep enough to leave the file name room bytes, below
	// a directory that does not exist, so a path that fits is ENOENT.
	series := filepath.Join(t.TempDir(), "missing")
	for want := organizer.MaxFilePathBytes - room - len(season) - 1; len(series) < want; {
		series += "/" + strings.Repeat("d", min(200, want-len(series)-1))
	}
	eps := []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 2, Title: strings.Repeat("x", 600)}}
	ef := domain.EpisodeFile{Quality: domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision())}
	path := organizer.NewTVBuilder(cfg).BuildFilePath(eps, domain.Series{Title: "Show", Path: series, SeasonFolder: true}, ef, ".mkv", nil)
	if len(path) != organizer.MaxFilePathBytes {
		t.Fatalf("built a %d-byte path %q, want the title truncated to exactly %d bytes", len(path), path, organizer.MaxFilePathBytes)
	}
	if _, err := os.Lstat(path); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("the built path = %v, want ENOENT: the kernel must accept its length", err)
	}
	if _, err := os.Lstat(path + "a"); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("one byte more = %v, want ENAMETOOLONG: the budget is not at the limit", err)
	}
}
