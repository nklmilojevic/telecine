package crashtest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// seedLibrary creates the root folders, one quality profile and the
// download client row every scenario shares. It returns the client id.
func seedLibrary(ctx context.Context, w *World) (int64, error) {
	q := w.Store.WriteQueries()
	now := w.Now.Format(time.RFC3339Nano)
	if _, err := q.CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: w.Movies, Accessible: 1, MediaType: string(domain.MediaTypeMovie), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		return 0, err
	}
	if _, err := q.CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: w.TV, Accessible: 1, MediaType: string(domain.MediaTypeSeries), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		return 0, err
	}
	qualities := []domain.Quality{domain.QualityWEBDL720p, domain.QualityWEBDL1080p, domain.QualityBluray1080p}
	items := make([]domain.QualityProfileItem, 0, len(qualities))
	for _, qual := range qualities {
		items = append(items, domain.QualityProfileItem{Quality: &qual, Allowed: true})
		if _, err := q.UpsertQualityDefinition(ctx, sqlc.UpsertQualityDefinitionParams{QualityID: int64(qual.ID), Title: qual.Name, Weight: 1}); err != nil {
			return 0, err
		}
	}
	itemsJSON, err := json.Marshal(items)
	if err != nil {
		return 0, err
	}
	if _, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD", UpgradeAllowed: 1, Cutoff: int64(domain.QualityBluray1080p.ID), ItemsJson: string(itemsJSON),
		FormatItemsJson: "[]", LanguageID: int64(domain.LanguageEnglish.ID),
	}); err != nil {
		return 0, err
	}
	row, err := q.CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind: string(domain.DownloadClientKindQBittorrent), Name: "fake", Enabled: 1, Priority: 1,
		RemoveCompletedDownloads: 1, RemoveFailedDownloads: 0,
		SettingsJson: `{"host":"localhost","port":8080,"category":"movies","tvCategory":"tv"}`, TagsJson: "[]",
	})
	if err != nil {
		return 0, err
	}
	return row.ID, nil
}

func (w *World) profileID(ctx context.Context) (int64, error) {
	var id int64
	err := w.Store.ReaderDB().QueryRowContext(ctx, `SELECT MIN(id) FROM quality_profiles WHERE name = 'HD'`).Scan(&id)
	return id, err
}

// AddMovie creates a monitored, released movie under the movie root.
func (w *World) AddMovie(ctx context.Context, title string, year, tmdbID int) (sqlc.Movie, error) {
	profile, err := w.profileID(ctx)
	if err != nil {
		return sqlc.Movie{}, err
	}
	dir := filepath.Join(w.Movies, fmt.Sprintf("%s (%d)", title, year))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return sqlc.Movie{}, err
	}
	released := sql.NullString{String: time.Date(year, 6, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano), Valid: true}
	return w.Store.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: int64(tmdbID), Title: title, OriginalTitle: title, SortTitle: strings.ToLower(title),
		CleanTitle: strings.ToLower(strings.ReplaceAll(title, " ", "")), Year: int64(year),
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased), Monitored: 1,
		Path: dir, RootFolderPath: w.Movies, QualityProfileID: profile, OriginalLanguageID: int64(domain.LanguageEnglish.ID),
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]",
		InCinemas: released, PhysicalRelease: released, DigitalRelease: released, AddedAt: w.Now.Format(time.RFC3339Nano),
	})
}

// AddSeries creates a monitored series with one season of episodes that have aired.
func (w *World) AddSeries(ctx context.Context, title string, tvdbID, episodes int) (sqlc.Series, []sqlc.Episode, error) {
	profile, err := w.profileID(ctx)
	if err != nil {
		return sqlc.Series{}, nil, err
	}
	q := w.Store.WriteQueries()
	dir := filepath.Join(w.TV, title)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return sqlc.Series{}, nil, err
	}
	series, err := q.CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID: int64(tvdbID), Title: title, OriginalTitle: title, SortTitle: strings.ToLower(title),
		CleanTitle: strings.ToLower(strings.ReplaceAll(title, " ", "")), TitleSlug: strings.ToLower(strings.ReplaceAll(title, " ", "-")),
		Year: 2022, Runtime: 45, Status: string(domain.SeriesStatusContinuing), SeriesType: string(domain.SeriesTypeStandard),
		Monitored: 1, SeasonFolder: 1, Path: dir, RootFolderPath: w.TV, QualityProfileID: profile,
		OriginalLanguageID: int64(domain.LanguageEnglish.ID), GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]",
		AddedAt: w.Now.Format(time.RFC3339Nano),
	})
	if err != nil {
		return sqlc.Series{}, nil, err
	}
	if _, err := q.UpsertSeason(ctx, sqlc.UpsertSeasonParams{SeriesID: series.ID, SeasonNumber: 1, Monitored: 1}); err != nil {
		return sqlc.Series{}, nil, err
	}
	eps := make([]sqlc.Episode, 0, episodes)
	for i := 1; i <= episodes; i++ {
		air := w.Now.AddDate(0, 0, -(30 - i))
		ep, err := q.CreateEpisode(ctx, sqlc.CreateEpisodeParams{
			SeriesID: series.ID, TvdbID: int64(tvdbID*1000 + i), SeasonNumber: 1, EpisodeNumber: int64(i),
			Title: fmt.Sprintf("Episode %d", i), AirDate: air.Format("2006-01-02"),
			AirDateUtc: sql.NullString{String: air.Format(time.RFC3339Nano), Valid: true}, Runtime: 45, Monitored: 1,
		})
		if err != nil {
			return sqlc.Series{}, nil, err
		}
		eps = append(eps, ep)
	}
	return series, eps, nil
}

// RecordTVGrab records, at date, the grab that fixes which episodes a
// download targets: its download job, as a grab creates it, and the
// grabbed history row, which nothing reads to decide anything.
func (w *World) RecordTVGrab(ctx context.Context, date time.Time, seriesID int64, downloadID, title string, episodeIDs ...int64) error {
	ids, err := json.Marshal(episodeIDs)
	if err != nil {
		return err
	}
	return w.Store.WithTx(ctx, func(q *sqlc.Queries) error {
		if _, err := q.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
			SeriesID: sql.NullInt64{Int64: seriesID, Valid: true}, SourceTitle: title,
			EventType: string(domain.HistoryEventGrabbed), DownloadID: downloadID,
			DataJson: fmt.Sprintf(`{"downloadClientId":%d,"episodeIds":%s}`, w.Client.Config().ID, ids),
			Date:     date.UTC().Format(time.RFC3339),
		}); err != nil {
			return err
		}
		grab, err := json.Marshal(map[string]string{"title": title})
		if err != nil {
			return err
		}
		_, err = jobs.Create(ctx, q, jobs.New{
			ClientID: w.Client.Config().ID, DownloadID: downloadID, Origin: domain.DownloadJobOriginGrab,
			MediaType: domain.MediaTypeSeries, SeriesID: seriesID, EpisodeIDs: episodeIDs, ReleaseTitle: title,
			Protocol: w.Client.Protocol(), GrabJSON: string(grab), State: domain.DownloadJobGrabbed, AddedAt: date,
		}, date)
		return err
	})
}

// WriteFile creates a file with content, old enough to count as finished.
func (w *World) WriteFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return err
	}
	old := w.Now.Add(-time.Hour)
	return os.Chtimes(path, old, old)
}

// UseUsenetClient turns the download client into a SABnzbd client, whose job
// ids can be reused for different content.
func (w *World) UseUsenetClient(ctx context.Context) error {
	if _, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE download_clients SET kind = ? WHERE id = ?`,
		string(domain.DownloadClientKindSABnzbd), w.Client.cfg.ID); err != nil {
		return err
	}
	w.Client.cfg.Kind = domain.DownloadClientKindSABnzbd
	return nil
}

// CompletedItem describes a finished download whose files are in dir. As in
// the qBittorrent client, a torrent that is still seeding may be neither
// moved nor removed; once stopped it may be both. Usenet jobs are done when
// complete.
func (w *World) CompletedItem(id, title, dir string, addedAt time.Time, category string, stopped bool) download.DownloadItem {
	usenet := w.Client.Protocol() == domain.ProtocolUsenet
	return download.DownloadItem{
		DownloadID: id, Title: title, Category: category, Protocol: w.Client.Protocol(),
		Status: download.ItemStatusCompleted, OutputPath: dir, AddedAt: &addedAt,
		CanMoveFiles: stopped || usenet, CanBeRemoved: stopped || usenet, TotalSize: 1000,
	}
}

// ContentSum returns the hex SHA-256 of content, as invariants.Keeper expects.
func ContentSum(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:])
}
