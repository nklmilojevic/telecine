package scheduler

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func downloadClientEntryFromSQLC(r sqlc.DownloadClient) (downloadClientEntry, error) {
	cfg, err := downloadClientConfigFromSQLC(r)
	if err != nil {
		return downloadClientEntry{}, err
	}
	var rawMap map[string]any
	if strings.TrimSpace(r.SettingsJson) != "" {
		_ = json.Unmarshal([]byte(r.SettingsJson), &rawMap)
	}
	movieCat, tvCat := download.ExtractCategories(rawMap)
	return downloadClientEntry{
		cfg:           cfg,
		movieCategory: movieCat,
		tvCategory:    tvCat,
	}, nil
}

func downloadClientConfigFromSQLC(r sqlc.DownloadClient) (domain.DownloadClientConfig, error) {
	kind := domain.DownloadClientKind(r.Kind)
	settings, serr := domain.UnmarshalDownloadClientSettings(kind, []byte(r.SettingsJson))
	if serr != nil {
		return domain.DownloadClientConfig{}, fmt.Errorf("unmarshal download client %d settings: %w", r.ID, serr)
	}
	tags, terr := decodeInt64Slice(r.TagsJson)
	if terr != nil {
		return domain.DownloadClientConfig{}, fmt.Errorf("unmarshal download client %d tags: %w", r.ID, terr)
	}
	return domain.DownloadClientConfig{
		ID:                       r.ID,
		Kind:                     kind,
		Name:                     r.Name,
		Enabled:                  r.Enabled != 0,
		Priority:                 int(r.Priority),
		RemoveCompletedDownloads: r.RemoveCompletedDownloads != 0,
		RemoveFailedDownloads:    r.RemoveFailedDownloads != 0,
		Tags:                     tags,
		Settings:                 settings,
	}, nil
}

func decodeInt64Slice(raw string) ([]int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var out []int64
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func movieFromSQLC(row sqlc.Movie) domain.Movie {
	var col *domain.Collection
	if row.CollectionTmdbID.Valid {
		col = &domain.Collection{
			TMDBID: int(row.CollectionTmdbID.Int64),
			Title:  row.CollectionTitle,
		}
	}
	origLang, ok := domain.LanguageByID(int(row.OriginalLanguageID))
	if !ok {
		origLang = domain.LanguageUnknown
	}
	var secYear *int
	if row.SecondaryYear.Valid {
		v := int(row.SecondaryYear.Int64)
		secYear = &v
	}
	var inCinemas, phys, dig, lastSync, lastSearch *time.Time
	if row.InCinemas.Valid {
		if t, err := parseTimestamp(row.InCinemas.String); err == nil {
			inCinemas = &t
		}
	}
	if row.PhysicalRelease.Valid {
		if t, err := parseTimestamp(row.PhysicalRelease.String); err == nil {
			phys = &t
		}
	}
	if row.DigitalRelease.Valid {
		if t, err := parseTimestamp(row.DigitalRelease.String); err == nil {
			dig = &t
		}
	}
	if row.LastInfoSync.Valid {
		if t, err := parseTimestamp(row.LastInfoSync.String); err == nil {
			lastSync = &t
		}
	}
	if row.LastSearchTime.Valid {
		if t, err := parseTimestamp(row.LastSearchTime.String); err == nil {
			lastSearch = &t
		}
	}
	addedAt, _ := parseTimestamp(row.AddedAt)

	return domain.Movie{
		ID:                  row.ID,
		TMDBID:              int(row.TmdbID),
		IMDbID:              row.ImdbID,
		Title:               row.Title,
		OriginalTitle:       row.OriginalTitle,
		SortTitle:           row.SortTitle,
		CleanTitle:          row.CleanTitle,
		Year:                int(row.Year),
		SecondaryYear:       secYear,
		Overview:            row.Overview,
		Runtime:             int(row.Runtime),
		Status:              domain.MovieStatus(row.Status),
		MinimumAvailability: domain.MovieStatus(row.MinimumAvailability),
		Monitored:           row.Monitored != 0,
		Path:                row.Path,
		RootFolderPath:      row.RootFolderPath,
		QualityProfileID:    row.QualityProfileID,
		Collection:          col,
		OriginalLanguage:    origLang,
		Certification:       row.Certification,
		InCinemas:           inCinemas,
		PhysicalRelease:     phys,
		DigitalRelease:      dig,
		AddedAt:             addedAt,
		LastInfoSync:        lastSync,
		LastSearchTime:      lastSearch,
	}
}

func movieFileFromSQLC(row sqlc.MovieFile) (domain.MovieFile, error) {
	var quality domain.QualityModel
	if strings.TrimSpace(row.QualityJson) != "" {
		if err := json.Unmarshal([]byte(row.QualityJson), &quality); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal quality JSON for movie_file %d: %w", row.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(row.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(row.LanguagesJson), &langs); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal languages JSON for movie_file %d: %w", row.ID, err)
		}
	}
	var mi *domain.MediaInfo
	if row.MediaInfoJson.Valid && strings.TrimSpace(row.MediaInfoJson.String) != "" {
		var decoded domain.MediaInfo
		if err := json.Unmarshal([]byte(row.MediaInfoJson.String), &decoded); err != nil {
			return domain.MovieFile{}, fmt.Errorf("unmarshal media_info JSON for movie_file %d: %w", row.ID, err)
		}
		mi = &decoded
	}
	addedAt, _ := parseTimestamp(row.DateAdded)
	return domain.MovieFile{
		ID:               row.ID,
		MovieID:          row.MovieID,
		RelativePath:     row.RelativePath,
		Path:             row.Path,
		Size:             row.Size,
		DateAdded:        addedAt,
		OriginalFilePath: row.OriginalFilePath,
		SceneName:        row.SceneName,
		ReleaseGroup:     row.ReleaseGroup,
		Edition:          row.Edition,
		Quality:          quality,
		Languages:        langs,
		IndexerFlags:     domain.IndexerFlag(row.IndexerFlags),
		MediaInfo:        mi,
	}, nil
}

func seriesFromSQLC(row sqlc.Series) (domain.Series, error) {
	origLang, ok := domain.LanguageByID(int(row.OriginalLanguageID))
	if !ok {
		origLang = domain.LanguageUnknown
	}
	var genres []string
	if strings.TrimSpace(row.GenresJson) != "" {
		if err := json.Unmarshal([]byte(row.GenresJson), &genres); err != nil {
			return domain.Series{}, fmt.Errorf("unmarshal series %d genres: %w", row.ID, err)
		}
	}
	var ratings domain.Ratings
	if strings.TrimSpace(row.RatingsJson) != "" {
		if err := json.Unmarshal([]byte(row.RatingsJson), &ratings); err != nil {
			return domain.Series{}, fmt.Errorf("unmarshal series %d ratings: %w", row.ID, err)
		}
	}
	var images []domain.Image
	if strings.TrimSpace(row.ImagesJson) != "" {
		if err := json.Unmarshal([]byte(row.ImagesJson), &images); err != nil {
			return domain.Series{}, fmt.Errorf("unmarshal series %d images: %w", row.ID, err)
		}
	}
	var firstAired, lastSync *time.Time
	if row.FirstAired.Valid && strings.TrimSpace(row.FirstAired.String) != "" {
		if t, err := parseTimestamp(row.FirstAired.String); err == nil {
			firstAired = &t
		}
	}
	if row.LastInfoSync.Valid && strings.TrimSpace(row.LastInfoSync.String) != "" {
		if t, err := parseTimestamp(row.LastInfoSync.String); err == nil {
			lastSync = &t
		}
	}
	addedAt, _ := parseTimestamp(row.AddedAt)

	return domain.Series{
		ID:                row.ID,
		TVDBID:            int(row.TvdbID),
		TMDBID:            int(row.TmdbID),
		IMDbID:            row.ImdbID,
		TVMazeID:          int(row.TvmazeID),
		Title:             row.Title,
		OriginalTitle:     row.OriginalTitle,
		SortTitle:         row.SortTitle,
		CleanTitle:        row.CleanTitle,
		TitleSlug:         row.TitleSlug,
		Year:              int(row.Year),
		Overview:          row.Overview,
		Runtime:           int(row.Runtime),
		Network:           row.Network,
		AirTime:           row.AirTime,
		Certification:     row.Certification,
		Status:            domain.SeriesStatus(row.Status),
		SeriesType:        domain.SeriesType(row.SeriesType),
		Monitored:         row.Monitored != 0,
		SeasonFolder:      row.SeasonFolder != 0,
		UseSceneNumbering: row.UseSceneNumbering != 0,
		Path:              row.Path,
		RootFolderPath:    row.RootFolderPath,
		QualityProfileID:  row.QualityProfileID,
		OriginalLanguage:  origLang,
		Genres:            genres,
		Ratings:           ratings,
		Images:            images,
		FirstAired:        firstAired,
		AddedAt:           addedAt,
		LastInfoSync:      lastSync,
	}, nil
}

func episodeFromSQLC(row sqlc.Episode) domain.Episode {
	var absNum, sceneSeason, sceneEp, sceneAbs *int
	if row.AbsoluteEpisodeNumber.Valid {
		v := int(row.AbsoluteEpisodeNumber.Int64)
		absNum = &v
	}
	if row.SceneSeasonNumber.Valid {
		v := int(row.SceneSeasonNumber.Int64)
		sceneSeason = &v
	}
	if row.SceneEpisodeNumber.Valid {
		v := int(row.SceneEpisodeNumber.Int64)
		sceneEp = &v
	}
	if row.SceneAbsoluteEpisodeNumber.Valid {
		v := int(row.SceneAbsoluteEpisodeNumber.Int64)
		sceneAbs = &v
	}
	var epFileID *int64
	if row.EpisodeFileID.Valid {
		v := row.EpisodeFileID.Int64
		epFileID = &v
	}
	var airDateUTC *time.Time
	if row.AirDateUtc.Valid && strings.TrimSpace(row.AirDateUtc.String) != "" {
		if t, err := parseTimestamp(row.AirDateUtc.String); err == nil {
			airDateUTC = &t
		}
	}
	return domain.Episode{
		ID:                         row.ID,
		SeriesID:                   row.SeriesID,
		TVDBID:                     int(row.TvdbID),
		SeasonNumber:               int(row.SeasonNumber),
		EpisodeNumber:              int(row.EpisodeNumber),
		AbsoluteEpisodeNumber:      absNum,
		SceneSeasonNumber:          sceneSeason,
		SceneEpisodeNumber:         sceneEp,
		SceneAbsoluteEpisodeNumber: sceneAbs,
		Title:                      row.Title,
		Overview:                   row.Overview,
		AirDate:                    row.AirDate,
		AirDateUTC:                 airDateUTC,
		Runtime:                    int(row.Runtime),
		Monitored:                  row.Monitored != 0,
		EpisodeFileID:              epFileID,
		FinaleType:                 row.FinaleType,
		Grabbed:                    row.Grabbed != 0,
	}
}

func episodeFileFromSQLC(row sqlc.EpisodeFile) (domain.EpisodeFile, error) {
	var quality domain.QualityModel
	if strings.TrimSpace(row.QualityJson) != "" {
		if err := json.Unmarshal([]byte(row.QualityJson), &quality); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal quality JSON for episode_file %d: %w", row.ID, err)
		}
	}
	var langs []domain.Language
	if strings.TrimSpace(row.LanguagesJson) != "" {
		if err := json.Unmarshal([]byte(row.LanguagesJson), &langs); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal languages JSON for episode_file %d: %w", row.ID, err)
		}
	}
	var mi *domain.MediaInfo
	if row.MediaInfoJson.Valid && strings.TrimSpace(row.MediaInfoJson.String) != "" {
		var decoded domain.MediaInfo
		if err := json.Unmarshal([]byte(row.MediaInfoJson.String), &decoded); err != nil {
			return domain.EpisodeFile{}, fmt.Errorf("unmarshal media_info JSON for episode_file %d: %w", row.ID, err)
		}
		mi = &decoded
	}
	addedAt, _ := parseTimestamp(row.DateAdded)
	return domain.EpisodeFile{
		ID:               row.ID,
		SeriesID:         row.SeriesID,
		SeasonNumber:     int(row.SeasonNumber),
		RelativePath:     row.RelativePath,
		Path:             row.Path,
		Size:             row.Size,
		DateAdded:        addedAt,
		OriginalFilePath: row.OriginalFilePath,
		SceneName:        row.SceneName,
		ReleaseGroup:     row.ReleaseGroup,
		Quality:          quality,
		Languages:        langs,
		IndexerFlags:     domain.IndexerFlag(row.IndexerFlags),
		MediaInfo:        mi,
	}, nil
}
