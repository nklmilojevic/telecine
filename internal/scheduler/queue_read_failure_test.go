package scheduler_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// When the queue cannot be read, a search or RSS sync does not grab: it
// cannot tell an approved release from one already downloading.
func TestAnUnreadableQueueStopsAutomaticMovieGrabs(t *testing.T) {
	for name, run := range map[string]func(context.Context, *scheduler.Service, int64) error{
		"search": func(ctx context.Context, svc *scheduler.Service, movieID int64) error {
			_, err := svc.SearchMovies(ctx, []int64{movieID}, false)
			return err
		},
		"rss": func(ctx context.Context, svc *scheduler.Service, _ int64) error {
			res, err := svc.RssSync(ctx)
			if err == nil && len(res.GrabErrors) == 0 {
				return nil
			}
			return errors.Join(err, fmt.Errorf("%v", res.GrabErrors))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			st, svc, client, movie, row := newMovieSearchWorld(t, scheduler.WithFreeSpaceProvider(fixedAmpleFreeSpaceProvider))
			// A live job whose row cannot be read breaks the queue.
			if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO download_jobs
				(client_id, download_id, origin, media_type, state, size, added_at, created_at, updated_at)
				VALUES (?, 'BROKEN', 'external', 'movie', 'downloading', 'not a size', 't', 't', 't')`, row.ID); err != nil {
				t.Fatal(err)
			}
			if err := run(ctx, svc, movie.ID); err == nil || !strings.Contains(err.Error(), "list download jobs") {
				t.Fatalf("error = %v, want the queue read's failure", err)
			}
			if added := client.snapshotAdded(); len(added) != 0 {
				t.Fatalf("grabbed %v without reading the queue", added)
			}
		})
	}
}

// newMovieSearchWorld is a movie, an indexer serving one approved release
// of it, and a client; opts configure the service.
func newMovieSearchWorld(t *testing.T, opts ...scheduler.ServiceOption) (*store.Store, *scheduler.Service, *mockDownloadClient, sqlc.Movie, sqlc.DownloadClient) {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	st := openTestStore(t, base)
	_, movie := seedTestProfileAndMovie(t, st, filepath.Join(base, "movies"), "Dune", 2021, 438631, "tt1160419")
	if _, err := st.WriteQueries().UpsertQualityDefinition(ctx, sqlc.UpsertQualityDefinitionParams{
		QualityID: int64(domain.QualityBluray1080p.ID), Title: domain.QualityBluray1080p.Name, Weight: 1,
	}); err != nil {
		t.Fatal(err)
	}
	torrent, err := indexer.BuildTorrent("Dune.2021.1080p.BluRay.x264-GRP.mkv", []byte("content"), "http://tracker/ann")
	if err != nil {
		t.Fatal(err)
	}
	meta, err := indexer.ParseTorrent(torrent)
	if err != nil {
		t.Fatal(err)
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = io.WriteString(w, buildTorznabFeedXML(torznabItemXML("Dune.2021.1080p.BluRay.x264-GRP", "guid", srv.URL+"/dl.torrent", 2000*1024*1024, meta.InfoHash, 438631, 40)))
		case "/dl.torrent":
			_, _ = w.Write(torrent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	seedTorznabIndexer(t, st, "Torznab", srv.URL, 10)
	settings, _ := json.Marshal(domain.QBittorrentSettings{Host: "localhost", Port: 8080})
	row, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind: string(domain.DownloadClientKindQBittorrent), Name: "qbit", Enabled: 1, Priority: 1,
		SettingsJson: string(settings), TagsJson: "[]",
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &mockDownloadClient{cfg: domain.DownloadClientConfig{ID: row.ID, Kind: domain.DownloadClientKindQBittorrent, Name: row.Name, Enabled: true, Priority: 1}}
	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store: st, DownloadClientFactory: func(domain.DownloadClientConfig) (download.Client, error) { return client, nil },
	}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return st, svc, client, movie, row
}
