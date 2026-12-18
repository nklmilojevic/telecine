package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func openTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "telecine.db")
	s, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return s, dbPath
}

func TestMigrationIdempotency(t *testing.T) {
	ctx := context.Background()
	s, dbPath := openTestStore(t)

	// Re-run Migrate directly on open writer.
	if err := store.Migrate(ctx, s.WriterDB()); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}

	want := migrationFiles(t)
	var count int
	if err := s.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if count != want {
		t.Fatalf("%d migration files, %d applied", want, count)
	}

	// Close and reopen repeatedly.
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	for i := range 3 {
		reopened, err := store.Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("reopen %d failed: %v", i, err)
		}
		var reopenedCount int
		if err := reopened.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&reopenedCount); err != nil {
			_ = reopened.Close()
			t.Fatalf("count on reopen %d: %v", i, err)
		}
		if reopenedCount != want {
			_ = reopened.Close()
			t.Fatalf("expected %d migrations on reopen %d, got %d", want, i, reopenedCount)
		}
		if err := reopened.Close(); err != nil {
			t.Fatalf("close reopen %d: %v", i, err)
		}
	}
}

func TestPragmasAndForeignKeyAndReadOnlyEnforcement(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)

	wState, err := store.InspectPragmas(ctx, s.WriterDB())
	if err != nil {
		t.Fatalf("inspect writer pragmas: %v", err)
	}
	if !strings.EqualFold(wState.JournalMode, "wal") || wState.BusyTimeout != 5000 || wState.ForeignKeys != 1 || wState.Synchronous != 1 || wState.QueryOnly != 0 {
		t.Fatalf("unexpected writer pragmas: %+v", wState)
	}

	// Pin 4 concurrent connections in the reader pool to verify EVERY pooled connection has the pragmas.
	conns := make([]*sql.Conn, 4)
	for i := range conns {
		conn, err := s.ReaderDB().Conn(ctx)
		if err != nil {
			for j := 0; j < i; j++ {
				_ = conns[j].Close()
			}
			t.Fatalf("acquire reader conn %d: %v", i, err)
		}
		conns[i] = conn
	}

	for i, c := range conns {
		var jm string
		var bt, fk, syn, qo int
		if err := c.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&jm); err != nil {
			t.Fatalf("reader conn %d journal_mode: %v", i, err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&bt); err != nil {
			t.Fatalf("reader conn %d busy_timeout: %v", i, err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
			t.Fatalf("reader conn %d foreign_keys: %v", i, err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&syn); err != nil {
			t.Fatalf("reader conn %d synchronous: %v", i, err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&qo); err != nil {
			t.Fatalf("reader conn %d query_only: %v", i, err)
		}
		if !strings.EqualFold(jm, "wal") || bt != 5000 || fk != 1 || syn != 1 || qo != 1 {
			t.Fatalf("reader conn %d unexpected pragmas: jm=%s bt=%d fk=%d syn=%d qo=%d", i, jm, bt, fk, syn, qo)
		}
	}
	// Release pinned connections before querying ReaderDB again (pool max is 4 on <=4-core hosts).
	for _, c := range conns {
		_ = c.Close()
	}

	// Reader must reject writes.
	if _, err := s.ReaderDB().ExecContext(ctx, `INSERT INTO tags (label) VALUES ('should-fail')`); err == nil {
		t.Fatalf("expected reader pool write to fail")
	}

	// Writer must enforce foreign keys (nonexistent movie_id in movie_files).
	_, err = s.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:      999999,
		RelativePath: "missing.mkv",
		DateAdded:    time.Now().UTC().Format(time.RFC3339),
		QualityJson:  "{}",
	})
	if err == nil {
		t.Fatalf("expected foreign key violation when inserting movie_file for nonexistent movie")
	}
}

func TestWithDurableTxRestoresNormalWriterMode(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)

	for _, name := range []string{"commit", "rollback", "cancel"} {
		t.Run(name, func(t *testing.T) {
			txCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			rollbackErr := errors.New("rollback requested")
			err := s.WithDurableTx(txCtx, func(q *sqlc.Queries) error {
				if _, err := q.UpsertSetting(txCtx, sqlc.UpsertSettingParams{
					Key: name, ValueJson: `true`, UpdatedAt: "2025-01-01T00:00:00Z",
				}); err != nil {
					t.Fatalf("write setting: %v", err)
				}
				switch name {
				case "rollback":
					return rollbackErr
				case "cancel":
					cancel()
				}
				return nil
			})
			_, readErr := s.ReadQueries().GetSetting(ctx, name)
			if name == "commit" {
				if err != nil || readErr != nil {
					t.Fatalf("durable write not committed: write=%v read=%v", err, readErr)
				}
			} else if err == nil || !errors.Is(readErr, sql.ErrNoRows) {
				t.Fatalf("durable write not rolled back: write=%v read=%v", err, readErr)
			}
			if name == "rollback" && !errors.Is(err, rollbackErr) {
				t.Fatalf("rollback error = %v, want %v", err, rollbackErr)
			}

			var synchronous int
			if err := s.WriterDB().QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&synchronous); err != nil {
				t.Fatalf("read writer synchronous mode: %v", err)
			}
			if synchronous != 1 {
				t.Fatalf("writer synchronous = %d, want NORMAL (1)", synchronous)
			}
		})
	}
}

func TestHighConcurrencyReadWriteContention(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)

	const (
		writers    = 8
		readers    = 16
		writesEach = 30
		readsEach  = 60
	)

	var wg sync.WaitGroup
	errCh := make(chan error, writers*writesEach+readers*readsEach)

	for w := range writers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := range writesEach {
				key := fmt.Sprintf("k-%d-%d", workerID, i)
				err := s.WithTx(ctx, func(q *sqlc.Queries) error {
					_, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{
						Key:       key,
						ValueJson: fmt.Sprintf(`{"worker":%d,"iter":%d}`, workerID, i),
						UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
					})
					return err
				})
				if err != nil {
					errCh <- fmt.Errorf("writer %d iter %d: %w", workerID, i, err)
				}
			}
		}(w)
	}

	for r := range readers {
		wg.Add(1)
		go func(readerID int) {
			defer wg.Done()
			for i := range readsEach {
				if _, err := s.ReadQueries().ListSettings(ctx); err != nil {
					errCh <- fmt.Errorf("reader %d iter %d: %w", readerID, i, err)
				}
			}
		}(r)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent contention error: %v", err)
	}

	rows, err := s.ReadQueries().ListSettings(ctx)
	if err != nil {
		t.Fatalf("ListSettings after contention: %v", err)
	}
	if len(rows) != writers*writesEach {
		t.Fatalf("expected %d settings rows, got %d", writers*writesEach, len(rows))
	}
}

func TestCRUDRoundTripsAcrossAllTables(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	// 1. Settings
	if _, err := s.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "host",
		ValueJson: `{"port":7878}`,
		UpdatedAt: nowStr,
	}); err != nil {
		t.Fatalf("UpsertSetting: %v", err)
	}
	setting, err := s.ReadQueries().GetSetting(ctx, "host")
	if err != nil || setting.ValueJson != `{"port":7878}` {
		t.Fatalf("GetSetting mismatch: %+v, err=%v", setting, err)
	}

	// 2. RootFolders
	free := int64(500_000_000_000)
	total := int64(1_000_000_000_000)
	rf, err := s.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       "/movies",
		Accessible: 1,
		FreeSpace:  sql.NullInt64{Int64: free, Valid: true},
		TotalSpace: sql.NullInt64{Int64: total, Valid: true},
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	})
	if err != nil || rf.Path != "/movies" {
		t.Fatalf("CreateRootFolder: %+v, err=%v", rf, err)
	}

	// 3. QualityDefinitions
	for _, def := range domain.DefaultQualityDefinitions() {
		var maxSz, prefSz sql.NullFloat64
		if def.MaxSize != nil {
			maxSz = sql.NullFloat64{Float64: *def.MaxSize, Valid: true}
		}
		if def.PreferredSize != nil {
			prefSz = sql.NullFloat64{Float64: *def.PreferredSize, Valid: true}
		}
		if _, err := s.WriteQueries().UpsertQualityDefinition(ctx, sqlc.UpsertQualityDefinitionParams{
			QualityID:     int64(def.Quality.ID),
			Title:         def.Title,
			GroupName:     def.GroupName,
			Weight:        int64(def.Weight),
			MinSize:       def.MinSize,
			MaxSize:       maxSz,
			PreferredSize: prefSz,
		}); err != nil {
			t.Fatalf("UpsertQualityDefinition %d: %v", def.Quality.ID, err)
		}
	}
	qdefs, err := s.ReadQueries().ListQualityDefinitions(ctx)
	if err != nil || len(qdefs) != 30 {
		t.Fatalf("expected 30 quality definitions, got %d, err=%v", len(qdefs), err)
	}

	// 4. CustomFormats
	cfSpecs, err := json.Marshal([]domain.CustomFormatSpecification{
		{Spec: domain.ReleaseTitleSpecification{Name: "HDR", Required: true, Pattern: `\bHDR10\b`}},
		{Spec: domain.NewOriginalLanguageSpecification("Orig", false, false, true)},
	})
	if err != nil {
		t.Fatalf("marshal cf specs: %v", err)
	}
	cf, err := s.WriteQueries().CreateCustomFormat(ctx, sqlc.CreateCustomFormatParams{
		Name:                            "HDR10",
		IncludeCustomFormatWhenRenaming: 1,
		SpecificationsJson:              string(cfSpecs),
	})
	if err != nil {
		t.Fatalf("CreateCustomFormat: %v", err)
	}
	gotCF, err := s.ReadQueries().GetCustomFormat(ctx, cf.ID)
	if err != nil || gotCF.Name != "HDR10" {
		t.Fatalf("GetCustomFormat: %+v, err=%v", gotCF, err)
	}

	// 5. QualityProfiles
	qp, err := s.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:                  "HD-1080p",
		UpgradeAllowed:        1,
		Cutoff:                int64(domain.QualityBluray1080p.ID),
		ItemsJson:             `[{"quality":{"id":7,"name":"Bluray-1080p"},"allowed":true}]`,
		MinFormatScore:        0,
		CutoffFormatScore:     10000,
		MinUpgradeFormatScore: 1,
		FormatItemsJson:       fmt.Sprintf(`[{"formatId":%d,"score":100}]`, cf.ID),
		LanguageID:            int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	// 6. Movies + AltTitles + MovieFiles + Tags + MovieTags
	movie, err := s.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              603,
		ImdbID:              "tt0133093",
		Title:               "The Matrix",
		OriginalTitle:       "The Matrix",
		SortTitle:           "matrix, the",
		CleanTitle:          "thematrix",
		Year:                1999,
		Runtime:             136,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                "/movies/The Matrix (1999)",
		RootFolderPath:      "/movies",
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  int64(domain.LanguageEnglish.ID),
		GenresJson:          `["Action","Sci-Fi"]`,
		RatingsJson:         `{"imdb":{"votes":2000000,"value":8.7,"type":"user"}}`,
		ImagesJson:          `[]`,
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	byTMDB, err := s.ReadQueries().GetMovieByTMDBID(ctx, 603)
	if err != nil || byTMDB.ID != movie.ID {
		t.Fatalf("GetMovieByTMDBID: %+v, err=%v", byTMDB, err)
	}
	byIMDb, err := s.ReadQueries().GetMovieByIMDbID(ctx, "tt0133093")
	if err != nil || len(byIMDb) != 1 || byIMDb[0].ID != movie.ID {
		t.Fatalf("GetMovieByIMDbID: %+v, err=%v", byIMDb, err)
	}

	// Unique tmdb_id constraint check.
	if _, err := s.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:           603,
		Title:            "Duplicate",
		QualityProfileID: qp.ID,
		AddedAt:          nowStr,
	}); err == nil {
		t.Fatalf("expected unique tmdb_id violation")
	}

	if _, err := s.WriteQueries().AddMovieAltTitle(ctx, sqlc.AddMovieAltTitleParams{
		MovieID:    movie.ID,
		SourceType: string(domain.AltTitleSourceTMDB),
		Title:      "Matrix",
		CleanTitle: "matrix",
	}); err != nil {
		t.Fatalf("AddMovieAltTitle: %v", err)
	}

	qmBytes, _ := json.Marshal(domain.NewQualityModel(domain.QualityBluray1080p, domain.NewRevision()))
	mf, err := s.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movie.ID,
		RelativePath:  "The Matrix (1999) Bluray-1080p.mkv",
		Path:          "/movies/The Matrix (1999)/The Matrix (1999) Bluray-1080p.mkv",
		Size:          12_000_000_000,
		DateAdded:     nowStr,
		ReleaseGroup:  "FraMeSToR",
		QualityJson:   string(qmBytes),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
		IndexerFlags:  int64(domain.IndexerFlagGInternal),
		MediaInfoJson: sql.NullString{String: `{"videoFormat":"x264","height":1080}`, Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}
	if _, err := s.ReadQueries().GetMovieFileByMovieID(ctx, movie.ID); err != nil {
		t.Fatalf("GetMovieFileByMovieID: %v", err)
	}
	_ = mf

	tag, err := s.WriteQueries().CreateTag(ctx, "4k-hdr")
	if err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	if err := s.WriteQueries().AddMovieTag(ctx, sqlc.AddMovieTagParams{MovieID: movie.ID, TagID: tag.ID}); err != nil {
		t.Fatalf("AddMovieTag: %v", err)
	}
	mTags, err := s.ReadQueries().ListMovieTags(ctx, movie.ID)
	if err != nil || len(mTags) != 1 || mTags[0].Label != "4k-hdr" {
		t.Fatalf("ListMovieTags: %+v, err=%v", mTags, err)
	}

	// 7. Providers: Indexer, DownloadClient, Notification, ImportList, RemotePathMapping
	if _, err := s.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindTorznab),
		Name:                    "Prowlarr",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		SettingsJson:            `{"baseUrl":"http://prowlarr:9696/1/"}`,
		TagsJson:                "[]",
	}); err != nil {
		t.Fatalf("CreateIndexer: %v", err)
	}

	if _, err := s.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:                     string(domain.DownloadClientKindQBittorrent),
		Name:                     "qBit",
		Enabled:                  1,
		Priority:                 1,
		RemoveCompletedDownloads: 1,
		RemoveFailedDownloads:    1,
		SettingsJson:             `{"host":"localhost","port":8080}`,
		TagsJson:                 "[]",
	}); err != nil {
		t.Fatalf("CreateDownloadClient: %v", err)
	}

	createdNotif, err := s.WriteQueries().CreateNotification(ctx, sqlc.CreateNotificationParams{
		Kind:         string(domain.NotificationKindDiscord),
		Name:         "Discord",
		Enabled:      1,
		MediaScope:   string(domain.MediaTypeMovie),
		TriggersJson: `{"onGrab":true,"onDownload":true}`,
		SettingsJson: `{"webhookUrl":"https://discord.com/api/webhooks/1/x"}`,
		TagsJson:     "[]",
	})
	if err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}
	if createdNotif.MediaScope != string(domain.MediaTypeMovie) {
		t.Fatalf("CreateNotification MediaScope = %q, want %q", createdNotif.MediaScope, domain.MediaTypeMovie)
	}

	if _, err := s.WriteQueries().CreateImportList(ctx, sqlc.CreateImportListParams{
		Kind:                string(domain.ImportListKindTMDB),
		Name:                "TMDB Popular",
		Enabled:             1,
		EnableAuto:          1,
		QualityProfileID:    qp.ID,
		RootFolderPath:      "/movies",
		MinimumAvailability: string(domain.MovieStatusReleased),
		SettingsJson:        `{"source":"popular"}`,
		TagsJson:            "[]",
	}); err != nil {
		t.Fatalf("CreateImportList: %v", err)
	}

	if _, err := s.WriteQueries().CreateRemotePathMapping(ctx, sqlc.CreateRemotePathMappingParams{
		Host:       "qbittorrent",
		RemotePath: "/downloads/",
		LocalPath:  "/mnt/downloads/",
	}); err != nil {
		t.Fatalf("CreateRemotePathMapping: %v", err)
	}

	// 8. History & Blocklist
	if _, err := s.WriteQueries().CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
		MovieID:       sql.NullInt64{Int64: movie.ID, Valid: true},
		SourceTitle:   "The.Matrix.1999.1080p.BluRay",
		QualityJson:   string(qmBytes),
		LanguagesJson: `[{"id":1,"name":"English"}]`,
		EventType:     string(domain.HistoryEventGrabbed),
		DownloadID:    "dl-hash-1",
		DataJson:      `{"indexer":"Prowlarr"}`,
		Date:          nowStr,
	}); err != nil {
		t.Fatalf("CreateHistoryEvent: %v", err)
	}
	histByDL, err := s.ReadQueries().ListHistoryByDownloadID(ctx, "dl-hash-1")
	if err != nil || len(histByDL) != 1 {
		t.Fatalf("ListHistoryByDownloadID: %+v, err=%v", histByDL, err)
	}

	if _, err := s.WriteQueries().CreateBlocklistItem(ctx, sqlc.CreateBlocklistItemParams{
		MovieID:         movie.ID,
		SourceTitle:     "Bad.Release.1080p",
		QualityJson:     string(qmBytes),
		LanguagesJson:   `[]`,
		Protocol:        string(domain.ProtocolTorrent),
		Indexer:         "Prowlarr",
		TorrentInfohash: "abcdef123456",
		Message:         "sample only",
		Date:            nowStr,
	}); err != nil {
		t.Fatalf("CreateBlocklistItem: %v", err)
	}

	// 9. Commands
	cmd, err := s.WriteQueries().CreateCommand(ctx, sqlc.CreateCommandParams{
		Name:             "RefreshMovie",
		BodyJson:         fmt.Sprintf(`{"movieId":%d}`, movie.ID),
		Priority:         1,
		Status:           string(domain.CommandStatusQueued),
		TriggerSource:    string(domain.CommandTriggerManual),
		DeduplicationKey: fmt.Sprintf("refresh-%d", movie.ID),
		QueuedAt:         nowStr,
	})
	if err != nil {
		t.Fatalf("CreateCommand: %v", err)
	}
	activeCmd, err := s.ReadQueries().GetActiveCommandByDedupKey(ctx, fmt.Sprintf("refresh-%d", movie.ID))
	if err != nil || activeCmd.ID != cmd.ID {
		t.Fatalf("GetActiveCommandByDedupKey: %+v, err=%v", activeCmd, err)
	}
	if _, err := s.WriteQueries().UpdateCommandStatus(ctx, sqlc.UpdateCommandStatusParams{
		Status:    string(domain.CommandStatusCompleted),
		Message:   "done",
		StartedAt: sql.NullString{String: nowStr, Valid: true},
		EndedAt:   sql.NullString{String: nowStr, Valid: true},
		ID:        cmd.ID,
	}); err != nil {
		t.Fatalf("UpdateCommandStatus: %v", err)
	}
	if _, err := s.ReadQueries().GetActiveCommandByDedupKey(ctx, fmt.Sprintf("refresh-%d", movie.ID)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected no active command after completion, got err=%v", err)
	}

	// 10. MetadataCache & ImportExclusions
	if _, err := s.WriteQueries().UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey:    "tmdb:movie:603",
		PayloadJson: `{"id":603,"title":"The Matrix"}`,
		Etag:        `"v1"`,
		FetchedAt:   nowStr,
		ExpiresAt:   now.Add(24 * time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("UpsertMetadataCache: %v", err)
	}
	if _, err := s.WriteQueries().UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey:    "tmdb:movie:stale",
		PayloadJson: `{}`,
		FetchedAt:   now.Add(-48 * time.Hour).Format(time.RFC3339),
		ExpiresAt:   now.Add(-1 * time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("UpsertMetadataCache stale: %v", err)
	}
	pruned, err := s.WriteQueries().DeleteExpiredMetadataCache(ctx, nowStr)
	if err != nil || pruned != 1 {
		t.Fatalf("expected 1 pruned cache entry, got %d, err=%v", pruned, err)
	}

	if _, err := s.WriteQueries().CreateImportExclusion(ctx, sqlc.CreateImportExclusionParams{
		TmdbID:     999,
		MovieTitle: "Excluded Movie",
		MovieYear:  2024,
	}); err != nil {
		t.Fatalf("CreateImportExclusion: %v", err)
	}

	// 11. WithTx rollback test + Cascade delete test
	sentinel := errors.New("abort tx")
	if err := s.WithTx(ctx, func(q *sqlc.Queries) error {
		if _, err := q.CreateTag(ctx, "rolled-back"); err != nil {
			return err
		}
		return sentinel
	}); !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error from WithTx, got %v", err)
	}
	if _, err := s.ReadQueries().GetTagByLabel(ctx, "rolled-back"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected rolled-back tag not to exist, got err=%v", err)
	}

	if err := s.WriteQueries().DeleteMovie(ctx, movie.ID); err != nil {
		t.Fatalf("DeleteMovie: %v", err)
	}
	if _, err := s.ReadQueries().GetMovieFileByMovieID(ctx, movie.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected movie_file cascade deleted, got err=%v", err)
	}
	alts, err := s.ReadQueries().ListMovieAltTitles(ctx, movie.ID)
	if err != nil || len(alts) != 0 {
		t.Fatalf("expected alt titles cascade deleted, got %+v, err=%v", alts, err)
	}
}

func TestMigrateRestoresForeignKeysOnCanceledContext(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "canceled-migrate.db")
	dsn := "file:" + filepath.ToSlash(dbPath) + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"

	writer, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	defer func() { _ = writer.Close() }()
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)

	bg := context.Background()
	if _, err := writer.ExecContext(bg, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TEXT NOT NULL
		);
	`); err != nil {
		t.Fatalf("precreate schema_migrations: %v", err)
	}
	if _, err := writer.ExecContext(bg, `CREATE TEMP TABLE migrate_conn_marker (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create temp marker table: %v", err)
	}

	// Hold a write transaction on a second connection so Migrate advances past
	// PRAGMA foreign_keys = OFF and then fails with context.DeadlineExceeded
	// while executing 001_initial.sql.
	blocker, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open blocker: %v", err)
	}
	defer func() { _ = blocker.Close() }()
	blockConn, err := blocker.Conn(bg)
	if err != nil {
		t.Fatalf("acquire blocker conn: %v", err)
	}
	if _, err := blockConn.ExecContext(bg, `BEGIN IMMEDIATE`); err != nil {
		_ = blockConn.Close()
		t.Fatalf("begin immediate: %v", err)
	}

	migrateCtx, cancel := context.WithTimeout(bg, 150*time.Millisecond)
	defer cancel()
	err = store.Migrate(migrateCtx, writer)

	_, _ = blockConn.ExecContext(bg, `ROLLBACK`)
	_ = blockConn.Close()

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded from blocked Migrate, got %v", err)
	}
	if !strings.Contains(err.Error(), "execute migration 001_initial.sql") {
		t.Fatalf("expected error from executing 001_initial.sql, got %v", err)
	}

	checkConn, err := writer.Conn(bg)
	if err != nil {
		t.Fatalf("acquire writer conn for verification: %v", err)
	}
	defer func() { _ = checkConn.Close() }()

	var markerName string
	if err := checkConn.QueryRowContext(
		bg,
		`SELECT name FROM sqlite_temp_master WHERE type = 'table' AND name = 'migrate_conn_marker'`,
	).Scan(&markerName); err != nil {
		t.Fatalf("expected original pooled connection with temp marker table: %v", err)
	}

	var fk int
	if err := checkConn.QueryRowContext(bg, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("query PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("expected PRAGMA foreign_keys = 1 after canceled Migrate, got %d", fk)
	}
}

// migrationFiles counts the migrations the store embeds, which a fully
// migrated database records one row each: never fewer than the 21 already
// released, since a released migration is never removed.
func migrationFiles(t *testing.T) int {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("migrations", "*.sql"))
	if err != nil || len(files) < 21 {
		t.Fatalf("list migrations: %d files, want at least the 21 released, %v", len(files), err)
	}
	return len(files)
}
