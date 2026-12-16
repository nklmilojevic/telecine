package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

type fixedVideoProber struct{}

func (fixedVideoProber) Probe(_ context.Context, _ string) (*domain.MediaInfo, error) {
	return &domain.MediaInfo{
		ContainerFormat: "matroska",
		VideoFormat:     "h264",
		Height:          1080,
		Width:           1920,
		Resolution:      "1920x1080",
		RuntimeSeconds:  7200,
	}, nil
}

func (fixedVideoProber) Available(_ context.Context) error { return nil }

var _ mediainfo.Prober = fixedVideoProber{}

func TestSchedulerMovieImportSerializesWithSubtitleSidecarWrite(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	rootDir := filepath.Join(tmpDir, "movies")
	dlDir := filepath.Join(tmpDir, "downloads")
	for _, d := range []string{rootDir, dlDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if _, err := st.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       rootDir,
		Accessible: 1,
		MediaType:  string(domain.MediaTypeMovie),
		CreatedAt:  now.Format(time.RFC3339),
		UpdatedAt:  now.Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:            "HD",
		UpgradeAllowed:  1,
		Cutoff:          7,
		ItemsJson:       `[{"quality":{"id":4,"name":"HDTV-720p","source":"tv","resolution":720,"modifier":"none"},"allowed":true},{"quality":{"id":7,"name":"Bluray-1080p","source":"bluray","resolution":1080,"modifier":"none"},"allowed":true}]`,
		FormatItemsJson: `[]`,
		LanguageID:      1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieDir := filepath.Join(rootDir, "Contended Film (2024)")
	if err := os.MkdirAll(movieDir, 0o750); err != nil {
		t.Fatalf("mkdir movieDir: %v", err)
	}
	v1Path := filepath.Join(movieDir, "Contended.Film.2024.720p.HDTV.mkv")
	if err := os.WriteFile(v1Path, []byte("v1-video"), 0o640); err != nil {
		t.Fatalf("write v1Path: %v", err)
	}
	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              881234,
		ImdbID:              "tt0881234",
		Title:               "Contended Film",
		OriginalTitle:       "Contended Film",
		SortTitle:           "contended film",
		CleanTitle:          "contendedfilm",
		Year:                2024,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		QualityProfileID:    qp.ID,
		Path:                movieDir,
		RootFolderPath:      rootDir,
		OriginalLanguageID:  1,
		GenresJson:          `[]`,
		RatingsJson:         `{}`,
		ImagesJson:          `[]`,
		AddedAt:             now.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	q720, _ := json.Marshal(domain.QualityModel{Quality: domain.QualityHDTV720p})
	v1FileRow, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  filepath.Base(v1Path),
		Path:          v1Path,
		Size:          8,
		DateAdded:     now.Format(time.RFC3339),
		QualityJson:   string(q720),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile v1: %v", err)
	}

	libSvc, err := library.NewService(library.ServiceConfig{
		Store: st,
	})
	if err != nil {
		t.Fatalf("library.NewService: %v", err)
	}
	schedSvc, err := NewService(ServiceConfig{
		Store:               st,
		Library:             libSvc,
		Prober:              fixedVideoProber{},
		AllowedDownloadDirs: []string{dlDir},
		RootFolders:         []string{rootDir},
		ReadinessAge:        0,
		Clock:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("scheduler.NewService: %v", err)
	}

	// Verify the scheduler-built importer's default store lock contends with subtitle writes.
	imp, err := schedSvc.buildImporter(ctx)
	if err != nil {
		t.Fatalf("schedSvc.buildImporter: %v", err)
	}

	const srtPayload = "1\n00:00:01,000 --> 00:00:02,000\nContended subtitle\n"
	dl2Entered := make(chan struct{})
	dl2Release := make(chan struct{})
	var dl2ReleaseOnce sync.Once
	releaseDL2 := func() { dl2ReleaseOnce.Do(func() { close(dl2Release) }) }

	var mockURL string
	mockOS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/download":
			var body struct {
				FileID int64 `json:"file_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.FileID == 902 {
				_ = json.NewEncoder(w).Encode(map[string]any{"link": mockURL + "/dl/sub2.srt"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"link": mockURL + "/dl/sub1.srt"})
		case "/dl/sub1.srt":
			_, _ = io.WriteString(w, srtPayload)
		case "/dl/sub2.srt":
			close(dl2Entered)
			<-dl2Release
			_, _ = io.WriteString(w, srtPayload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(mockOS.Close)
	t.Cleanup(releaseDL2)
	mockURL = mockOS.URL

	// The first subtitle write pauses as it creates its temp file, which it
	// does inside its journal group, holding the movie's lock.
	subInCritical := make(chan struct{})
	releaseSubCritical := make(chan struct{})
	var releaseSubOnce, pauseOnce sync.Once
	releaseSub := func() { releaseSubOnce.Do(func() { close(releaseSubCritical) }) }
	t.Cleanup(releaseSub)
	subSvc := subtitle.NewService(st, mockOS.Client(), nil, nil, subtitle.WithFS(hookfs.New(func(op, from, _ string) error {
		if op == "create" && strings.HasSuffix(from, fsjournal.TempFileSuffix) {
			pauseOnce.Do(func() {
				close(subInCritical)
				<-releaseSubCritical
			})
		}
		return nil
	})))
	if err := subSvc.SeedDefaults(ctx); err != nil {
		t.Fatalf("subSvc.SeedDefaults: %v", err)
	}
	osCfg, _ := json.Marshal(subtitle.OpenSubtitlesSettings{
		BaseURL:  mockOS.URL,
		APIKey:   "key",
		Username: "u",
		Password: "p",
	})
	if _, err := subSvc.UpdateProvider(ctx, subtitle.ProviderKindOpenSubtitles, true, 1, osCfg); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}

	// Part 1: Pause while downloadForTarget holds the movie lock for its final critical section
	// and prove that the scheduler-built importer blocks on the same per-movie lock instead of
	// racing replacement.

	type subRes struct {
		sub subtitle.DiskSubtitle
		err error
	}
	subCh1 := make(chan subRes, 1)
	go func() {
		s, derr := subSvc.DownloadForMovie(ctx, movieRow.ID, subtitle.Candidate{
			ID:       "901",
			Provider: string(subtitle.ProviderKindOpenSubtitles),
			Language: "en",
			FileID:   901,
		})
		subCh1 <- subRes{sub: s, err: derr}
	}()

	select {
	case <-subInCritical:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for subtitle service to enter final critical section")
	}

	dl1Dir := filepath.Join(dlDir, "Contended.Film.2024.1080p.BluRay-GRP")
	if err := os.MkdirAll(dl1Dir, 0o750); err != nil {
		t.Fatalf("mkdir dl1Dir: %v", err)
	}
	dl1File := filepath.Join(dl1Dir, "Contended.Film.2024.1080p.BluRay-GRP.mkv")
	if err := os.WriteFile(dl1File, []byte("v2-upgrade-video"), 0o640); err != nil {
		t.Fatalf("write dl1File: %v", err)
	}
	readyTime := now.Add(-time.Minute)
	if err := os.Chtimes(dl1File, readyTime, readyTime); err != nil {
		t.Fatalf("chtimes dl1File: %v", err)
	}
	upgradeReq1 := importer.ImportRequest{
		DownloadID:          "dl-contended-1",
		Title:               "Contended.Film.2024.1080p.BluRay-GRP",
		SourcePath:          dl1Dir,
		AllowedDownloadDirs: []string{dlDir},
		MovieID:             movieRow.ID,
		Protocol:            domain.ProtocolTorrent,
		TransferMode:        importer.TransferModeCopy,
	}

	// While subtitle holds the movie lock, importer MUST contend and time out rather than replacing v1.
	shortCtx, cancelShort := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancelShort()
	if _, err := imp.ImportDownload(shortCtx, upgradeReq1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected scheduler importer to block on shared movie lock and return DeadlineExceeded, got %v", err)
	}
	filesWhileLocked, err := st.ReadQueries().ListMovieFilesByMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("ListMovieFilesByMovie: %v", err)
	}
	if len(filesWhileLocked) != 1 || filesWhileLocked[0].ID != v1FileRow.ID {
		t.Fatalf("movie file was replaced while subtitle held movie lock: %+v", filesWhileLocked)
	}

	// Release subtitle critical section and verify subtitle completes for v1, then importer replaces v1 -> v2.
	releaseSub()
	res1 := <-subCh1
	if res1.err != nil {
		t.Fatalf("first DownloadForMovie failed: %v", res1.err)
	}
	if !strings.HasPrefix(filepath.Base(res1.sub.Path), "Contended.Film.2024.720p.HDTV") {
		t.Fatalf("unexpected v1 sidecar path %q", res1.sub.Path)
	}
	impRes1, err := imp.ImportDownload(ctx, upgradeReq1)
	if err != nil {
		t.Fatalf("ImportDownload after subtitle lock release failed: %v", err)
	}
	if impRes1.MovieFile.ID == v1FileRow.ID {
		t.Fatalf("expected replacement movie file ID != %d", v1FileRow.ID)
	}
	v2Path := impRes1.DestinationPath

	// Part 2: Writes no longer pause. While a second subtitle download
	// is in provider HTTP I/O (outside the lock), a replacement import MUST proceed without blocking
	// and the subsequent subtitle revalidation MUST fail with ErrStaleMediaFile without writing a
	// sidecar for the superseded v2 file.
	subCh2 := make(chan subRes, 1)
	go func() {
		s, derr := subSvc.DownloadForMovie(ctx, movieRow.ID, subtitle.Candidate{
			ID:       "902",
			Provider: string(subtitle.ProviderKindOpenSubtitles),
			Language: "fr",
			FileID:   902,
		})
		subCh2 <- subRes{sub: s, err: derr}
	}()

	select {
	case <-dl2Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second provider download HTTP request")
	}

	dl2Dir := filepath.Join(dlDir, "Contended.Film.2024.1080p.REMUX-GRP")
	if err := os.MkdirAll(dl2Dir, 0o750); err != nil {
		t.Fatalf("mkdir dl2Dir: %v", err)
	}
	dl2File := filepath.Join(dl2Dir, "Contended.Film.2024.1080p.REMUX-GRP.mkv")
	if err := os.WriteFile(dl2File, []byte("v3-remux-video"), 0o640); err != nil {
		t.Fatalf("write dl2File: %v", err)
	}
	if err := os.Chtimes(dl2File, readyTime, readyTime); err != nil {
		t.Fatalf("chtimes dl2File: %v", err)
	}
	importCtx, cancelImport := context.WithTimeout(ctx, 3*time.Second)
	defer cancelImport()
	if _, err := imp.ImportDownload(importCtx, importer.ImportRequest{
		DownloadID:          "dl-contended-2",
		Title:               "Contended.Film.2024.1080p.REMUX-GRP",
		SourcePath:          dl2Dir,
		AllowedDownloadDirs: []string{dlDir},
		MovieID:             movieRow.ID,
		Protocol:            domain.ProtocolTorrent,
		TransferMode:        importer.TransferModeCopy,
	}); err != nil {
		t.Fatalf("ImportDownload during provider HTTP I/O failed (network I/O must not hold movie lock): %v", err)
	}

	releaseDL2()
	res2 := <-subCh2
	if !errors.Is(res2.err, subtitle.ErrStaleMediaFile) {
		t.Fatalf("expected ErrStaleMediaFile after concurrent replacement during provider HTTP I/O, got sub=%+v err=%v", res2.sub, res2.err)
	}
	staleSidecar := strings.TrimSuffix(v2Path, filepath.Ext(v2Path)) + ".fr.srt"
	if _, err := os.Lstat(staleSidecar); !os.IsNotExist(err) {
		t.Fatalf("stale sidecar %q should not have been written for superseded release, stat err=%v", staleSidecar, err)
	}
}
