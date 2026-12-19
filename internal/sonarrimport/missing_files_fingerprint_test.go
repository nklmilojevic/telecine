package sonarrimport_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/sonarrimport"
)

// The missing files a preview lists carry the fingerprint the import checks,
// and a backup whose missing file now comes from another source row at the
// same path no longer matches the reviewed preview.
func TestMissingFilesFingerprintIsBoundToTheSourceRows(t *testing.T) {
	ctx := context.Background()
	tvRoot := filepath.Join(t.TempDir(), "tv")
	dbPath, configXMLPath, _ := buildSyntheticSonarrV4FixtureAt(t, tvRoot)
	st, targetDB := openTempStore(t)
	opts := sonarrimport.Options{FromDB: dbPath, ConfigXML: configXMLPath, TargetDB: targetDB, TargetStore: st}

	dryOpts := opts
	dryOpts.DryRun = true
	dry, err := sonarrimport.Run(ctx, dryOpts)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(dry.MissingFiles) != 1 {
		t.Fatalf("dry run lists %+v, want one missing file", dry.MissingFiles)
	}
	snap, err := sonarrimport.ReadSnapshot(ctx, opts)
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	listed, err := sonarrimport.MissingFiles(snap, nil)
	if err != nil {
		t.Fatalf("missing files: %v", err)
	}
	if got := migrationfiles.Fingerprint(listed); got != dry.MissingFilesFingerprint {
		t.Fatalf("MissingFiles fingerprint %q, import report %q", got, dry.MissingFilesFingerprint)
	}

	src, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.ExecContext(ctx, `UPDATE EpisodeFiles SET Id = 89 WHERE Id = 88; UPDATE Episodes SET EpisodeFileId = 89 WHERE EpisodeFileId = 88`); err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	opts.SkipMissingFiles = true
	opts.ReviewedMissingFiles = dry.MissingFilesFingerprint
	if _, err := sonarrimport.Run(ctx, opts); !errors.Is(err, migrationfiles.ErrChangedSincePreview) {
		t.Fatalf("import after the source row changed: err = %v, want ErrChangedSincePreview", err)
	}
	// The refusal changed nothing.
	if series, err := st.ReadQueries().ListSeries(ctx); err != nil || len(series) != 0 {
		t.Fatalf("refused import wrote %d series (err=%v), want none", len(series), err)
	}
}

// A live Sonarr is read again for the import: a missing file whose API row
// was replaced at the same path since the preview no longer matches the
// reviewed fingerprint, and the import writes nothing.
func TestALiveMissingFileReplacedSincePreviewIsRefused(t *testing.T) {
	const key = "live-fingerprint-key"
	// The episode file is deliberately absent, under a root of the test's
	// own, so no file on the machine running it stands in for it.
	tvRoot := filepath.Join(t.TempDir(), "tv")
	seriesPath := filepath.Join(tvRoot, "Game of Thrones")
	jsonString := func(s string) string {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	rootJSON, seriesJSON := jsonString(tvRoot), jsonString(seriesPath)
	fileJSON := jsonString(filepath.Join(seriesPath, "Season 01", "S01E01.mkv"))
	var fileID atomic.Int64
	fileID.Store(301)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/rootfolder":
			_, _ = fmt.Fprintf(w, `[{"id":1,"path":%s,"accessible":true}]`, rootJSON)
		case "/api/v3/tag", "/api/v3/indexer", "/api/v3/downloadclient", "/api/v3/notification", "/api/v3/importlistexclusion":
			_, _ = w.Write([]byte(`[]`))
		case "/api/v3/qualityprofile":
			_, _ = w.Write([]byte(`[{"id":3,"name":"HDTV-1080p","upgradeAllowed":true,"cutoff":9,"items":[{"quality":{"id":9,"name":"HDTV-1080p"},"items":[],"allowed":true}],"language":{"id":1,"name":"English"}}]`))
		case "/api/v3/config/naming":
			_, _ = w.Write([]byte(`{"renameEpisodes":true,"replaceIllegalCharacters":true,"colonReplacementFormat":"smart","multiEpisodeStyle":"extend","standardEpisodeFormat":"{Series Title} - S{season:00}E{episode:00}","seriesFolderFormat":"{Series Title}","seasonFolderFormat":"Season {season:00}"}`))
		case "/api/v3/config/host":
			_, _ = w.Write([]byte(`{"apiKey":"` + key + `"}`))
		case "/api/v3/series":
			_, _ = fmt.Fprintf(w, `[{"id":11,"tvdbId":121361,"title":"Game of Thrones","year":2011,"status":"ended","seriesType":"standard","monitored":true,"seasonFolder":true,"path":%s,"rootFolderPath":%s,"qualityProfileId":3,"tags":[],"added":"2024-01-01T00:00:00Z","seasons":[{"seasonNumber":1,"monitored":true}]}]`, seriesJSON, rootJSON)
		case "/api/v3/episode":
			_, _ = fmt.Fprintf(w, `[{"id":201,"seriesId":11,"tvdbId":3254641,"episodeFileId":%d,"seasonNumber":1,"episodeNumber":1,"title":"Winter Is Coming","airDate":"2011-04-17","monitored":true}]`, fileID.Load())
		case "/api/v3/episodefile":
			_, _ = fmt.Fprintf(w, `[{"id":%d,"seriesId":11,"seasonNumber":1,"relativePath":"Season 01/S01E01.mkv","path":%s,"size":4000000,"dateAdded":"2024-01-02T00:00:00Z","quality":{"quality":{"id":9,"name":"HDTV-1080p"},"revision":{"version":1,"real":0,"isRepack":false}}}]`, fileID.Load(), fileJSON)
		case "/api/v3/blocklist", "/api/v3/history":
			_, _ = w.Write([]byte(`{"page":1,"pageSize":200,"totalRecords":0,"records":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	st, _ := openTempStore(t)
	opts := sonarrimport.Options{FromURL: srv.URL, FromAPIKey: key, TargetStore: st, PreserveAPIKey: true, HTTPClient: srv.Client()}
	dryOpts := opts
	dryOpts.DryRun = true
	dry, err := sonarrimport.Run(ctx, dryOpts)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(dry.MissingFiles) != 1 || dry.MissingFilesFingerprint == "" {
		t.Fatalf("preview lists %+v (fingerprint %q), want one missing file", dry.MissingFiles, dry.MissingFilesFingerprint)
	}

	// The same path, now another row.
	fileID.Store(302)
	opts.SkipMissingFiles = true
	opts.ReviewedMissingFiles = dry.MissingFilesFingerprint
	if _, err := sonarrimport.Run(ctx, opts); !errors.Is(err, migrationfiles.ErrChangedSincePreview) {
		t.Fatalf("import after the API row changed: err = %v, want ErrChangedSincePreview", err)
	}
	if series, err := st.ReadQueries().ListSeries(ctx); err != nil || len(series) != 0 {
		t.Fatalf("refused import wrote %d series (err=%v), want none", len(series), err)
	}

	// Unchanged, the reviewed preview is what the import finds.
	fileID.Store(301)
	if _, err := sonarrimport.Run(ctx, opts); err != nil {
		t.Fatalf("import of the reviewed preview: %v", err)
	}
	if series, err := st.ReadQueries().ListSeries(ctx); err != nil || len(series) != 1 {
		t.Fatalf("import wrote %d series (err=%v), want one", len(series), err)
	}
}
