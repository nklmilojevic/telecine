package v3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestManualImportAppliesRemotePathMappingsForDownloadID(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	// Create local download dir with a movie file.
	localMovieDir := filepath.Join(h.downloadsDir, "Inception.2010.1080p")
	if err := os.MkdirAll(localMovieDir, 0o750); err != nil {
		t.Fatalf("mkdir localMovieDir: %v", err)
	}
	localFile := filepath.Join(localMovieDir, "Inception.2010.1080p.BluRay.mkv")
	if err := os.WriteFile(localFile, []byte("fake-mkv-content"), 0o640); err != nil {
		t.Fatalf("write localFile: %v", err)
	}

	// Register a qBittorrent download client with host "qbit.internal" and a remote path mapping.
	qbitSettings, _ := json.Marshal(domain.QBittorrentSettings{Host: "qbit.internal", Port: 8080})
	dlRow, err := h.store.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "qBittorrent",
		Enabled:      1,
		Priority:     1,
		SettingsJson: string(qbitSettings),
		TagsJson:     `[]`,
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	if _, err := h.store.WriteQueries().CreateRemotePathMapping(ctx, sqlc.CreateRemotePathMappingParams{
		Host:       "qbit.internal",
		RemotePath: "/remote/downloads",
		LocalPath:  h.downloadsDir,
	}); err != nil {
		t.Fatalf("CreateRemotePathMapping: %v", err)
	}

	// Seed a tracked download in scheduler via stub download client pointing at the REMOTE path.
	h.dlClients[dlRow.ID] = &stubDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlRow.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     "qBittorrent",
			Enabled:  true,
			Settings: domain.QBittorrentSettings{Host: "qbit.internal", Port: 8080},
		},
		items: []download.DownloadItem{{
			DownloadID: "dl-remote-1",
			Title:      "Inception.2010.1080p.BluRay",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			OutputPath: "/remote/downloads/Inception.2010.1080p",
			TotalSize:  16,
		}},
	}
	if _, err := h.service.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}

	rec := h.doRaw(t, http.MethodGet, "/api/v3/manualimport?downloadId=dl-remote-1", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/manualimport status=%d body=%s", rec.Code, rec.Body.String())
	}
	var items []ManualImportResource
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("decode manualimport: %v", err)
	}
	wantLocal, err := filepath.EvalSymlinks(localFile)
	if err != nil {
		wantLocal = localFile
	}
	if len(items) != 1 || filepath.Clean(items[0].Path) != filepath.Clean(wantLocal) {
		t.Fatalf("expected mapped manual import item %q, got %+v", wantLocal, items)
	}
}

func TestManualImportScanReportsNotReadyAndContainsLateSymlinkEscape(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	// 1) Partial download file (.part) triggers importer.ErrDownloadNotReady and must NOT fall through to WalkDir.
	notReadyDir := filepath.Join(h.downloadsDir, "partial-release")
	if err := os.MkdirAll(notReadyDir, 0o750); err != nil {
		t.Fatalf("mkdir notReadyDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(notReadyDir, "movie.mkv.part"), []byte("partial"), 0o640); err != nil {
		t.Fatalf("write partial: %v", err)
	}
	if err := os.WriteFile(filepath.Join(notReadyDir, "movie.mkv"), []byte("video"), 0o640); err != nil {
		t.Fatalf("write video: %v", err)
	}
	_, err := h.srv.scanManualImportFiles(ctx, notReadyDir, notReadyDir, 120)
	if !errors.Is(err, importer.ErrDownloadNotReady) {
		t.Fatalf("expected ErrDownloadNotReady, got %v", err)
	}

	// 2) Symlink escaping baseDir installed after primary walk starts must be caught by fallback WalkDir containment.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.mkv")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o640); err != nil {
		t.Fatalf("write outsideFile: %v", err)
	}
	escapeDir := filepath.Join(h.downloadsDir, "symlink-escape")
	if err := os.MkdirAll(escapeDir, 0o750); err != nil {
		t.Fatalf("mkdir escapeDir: %v", err)
	}
	// Seed a benign video file so primary scanDownloadMedia reaches prober.Probe before failing.
	if err := os.WriteFile(filepath.Join(escapeDir, "legit.mkv"), []byte("video"), 0o640); err != nil {
		t.Fatalf("write legit.mkv: %v", err)
	}
	linkPath := filepath.Join(escapeDir, "escaped.mkv")
	prober := &symlinkInstallingProber{
		target:   outsideFile,
		linkPath: linkPath,
	}
	h.srv.prober = prober
	_, err = h.srv.scanManualImportFiles(ctx, escapeDir, escapeDir, 120)
	if !prober.called {
		t.Fatalf("expected primary scan to reach prober.Probe before entering fallback")
	}
	if prober.linkErr != nil {
		t.Fatalf("symlink fixture creation failed in Probe: %v", prober.linkErr)
	}
	if err == nil || (!errors.Is(err, importer.ErrPathTraversal) && !errors.Is(err, importer.ErrPathOutsideAllowedRoot)) {
		t.Fatalf("expected fallback containment error for symlink escape, got %v", err)
	}
}

type symlinkInstallingProber struct {
	target   string
	linkPath string
	called   bool
	linkErr  error
}

func (p *symlinkInstallingProber) Probe(_ context.Context, _ string) (*domain.MediaInfo, error) {
	p.called = true
	p.linkErr = os.Symlink(p.target, p.linkPath)
	return nil, errors.New("ffprobe unavailable")
}

func (p *symlinkInstallingProber) Available(_ context.Context) error {
	return nil
}

var _ mediainfo.Prober = (*symlinkInstallingProber)(nil)

func TestManualImportRejectsPreMappingTraversalAndPropagatesMappingErrors(t *testing.T) {
	t.Parallel()

	h := newAPITestHarness(t)
	ctx := context.Background()

	dlClient, err := h.store.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "qbit-trav",
		Enabled:      1,
		Priority:     1,
		TagsJson:     "[]",
		SettingsJson: `{"host":"qbit.local","port":8080}`,
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}
	if _, err := h.store.WriteQueries().CreateRemotePathMapping(ctx, sqlc.CreateRemotePathMappingParams{
		Host:       "qbit.local",
		RemotePath: "/remote/downloads",
		LocalPath:  h.downloadsDir,
	}); err != nil {
		t.Fatalf("CreateRemotePathMapping: %v", err)
	}

	// 1) Tracked download with ".." traversal segment must be rejected BEFORE ApplyRemotePathMappings cleans it.
	// Use a self-contained directory inside h.downloadsDir so the regression never touches the host filesystem.
	mappedTarget := filepath.Join(h.downloadsDir, "escaped")
	if err := os.MkdirAll(mappedTarget, 0o750); err != nil {
		t.Fatalf("mkdir mappedTarget: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mappedTarget, "Escape.2026.1080p.BluRay.mkv"), []byte("video"), 0o640); err != nil {
		t.Fatalf("write mappedTarget video: %v", err)
	}
	h.dlClients[dlClient.ID] = &stubDownloadClient{
		cfg: domain.DownloadClientConfig{
			ID:       dlClient.ID,
			Kind:     domain.DownloadClientKindQBittorrent,
			Name:     "qbit-trav",
			Enabled:  true,
			Priority: 1,
			Settings: domain.QBittorrentSettings{Host: "qbit.local", Port: 8080},
		},
		items: []download.DownloadItem{{
			DownloadID: "dl-trav-1",
			Title:      "Escape.2026.1080p.BluRay",
			Protocol:   domain.ProtocolTorrent,
			Status:     download.ItemStatusCompleted,
			OutputPath: "/remote/downloads/nested/../escaped",
			TotalSize:  16,
		}},
	}
	if _, err := h.service.RefreshMonitoredDownloads(ctx); err != nil {
		t.Fatalf("RefreshMonitoredDownloads: %v", err)
	}

	rec := h.doRaw(t, http.MethodGet, "/api/v3/manualimport?downloadId=dl-trav-1", nil, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for pre-mapping traversal in tracked OutputPath, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 2) Malformed download client settings JSON must propagate with client ID context instead of falling back.
	badClient, err := h.store.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "qbit-bad-settings",
		Enabled:      1,
		Priority:     2,
		TagsJson:     "[]",
		SettingsJson: `{not-valid-json`,
	})
	if err != nil {
		t.Fatalf("CreateDownloadClient bad settings: %v", err)
	}
	if _, err := h.srv.applyDownloadRemotePathMappings(ctx, badClient.ID, "/remote/downloads/movie"); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("decode download client %d settings", badClient.ID)) {
		t.Fatalf("expected contextual settings decode error for client %d, got %v", badClient.ID, err)
	}

	// 3) Mapping list DB error (after GetDownloadClient succeeds with a live ctx) must propagate.
	if _, err := h.store.WriterDB().ExecContext(ctx, `ALTER TABLE remote_path_mappings RENAME TO remote_path_mappings_broken`); err != nil {
		t.Fatalf("rename remote_path_mappings: %v", err)
	}
	if _, err := h.srv.applyDownloadRemotePathMappings(ctx, dlClient.ID, "/remote/downloads/movie"); err == nil || !strings.Contains(err.Error(), "list remote path mappings") {
		t.Fatalf("expected list remote path mappings error, got %v", err)
	}
}
