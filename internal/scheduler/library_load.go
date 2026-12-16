package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

type mediaManagementStored struct {
	decision.MediaManagementConfig
	CopyUsingHardlinks *bool  `json:"copyUsingHardlinks,omitempty"`
	HardlinkEnabled    *bool  `json:"hardlinkEnabled,omitempty"`
	UseHardlinks       *bool  `json:"useHardlinks,omitempty"`
	RecycleBin         string `json:"recycleBin,omitempty"`
	RecycleBinPath     string `json:"recycleBinPath,omitempty"`
}

type tvMediaManagementStored struct {
	AutoUnmonitorPreviouslyDownloadedEpisodes *bool    `json:"autoUnmonitorPreviouslyDownloadedEpisodes,omitempty"`
	RecycleBin                                *string  `json:"recycleBin,omitempty"`
	RecycleBinPath                            *string  `json:"recycleBinPath,omitempty"`
	DownloadPropersAndRepacks                 *string  `json:"downloadPropersAndRepacks,omitempty"`
	SkipFreeSpaceCheckWhenGrabbing            *bool    `json:"skipFreeSpaceCheckWhenGrabbing,omitempty"`
	SkipFreeSpaceCheckWhenImporting           *bool    `json:"skipFreeSpaceCheckWhenImporting,omitempty"`
	MinimumFreeSpaceWhenImporting             *int64   `json:"minimumFreeSpaceWhenImporting,omitempty"`
	CopyUsingHardlinks                        *bool    `json:"copyUsingHardlinks,omitempty"`
	HardlinkEnabled                           *bool    `json:"hardlinkEnabled,omitempty"`
	UseHardlinks                              *bool    `json:"useHardlinks,omitempty"`
	ImportExtraFiles                          *bool    `json:"importExtraFiles,omitempty"`
	ExtraFileExtensions                       *string  `json:"extraFileExtensions,omitempty"`
	SeasonPackUpgrade                         *string  `json:"seasonPackUpgrade,omitempty"`
	SeasonPackUpgradeThreshold                *float64 `json:"seasonPackUpgradeThreshold,omitempty"`
	EnableCompletedDownloadHandling           *bool    `json:"enableCompletedDownloadHandling,omitempty"`
}

type tvMediaManagementSettings struct {
	downloadPropersAndRepacks            decision.ProperDownloadType
	seasonPackUpgrade                    decision.SeasonPackUpgradeType
	seasonPackUpgradeThreshold           float64
	hardlinkEnabled                      bool
	recycleBinPath                       string
	importExtraFiles                     bool
	extraFileExtensions                  []string
	autoUnmonitorPreviouslyDownloadedEps bool
	skipFreeSpaceCheckWhenGrabbing       bool
	skipFreeSpaceCheckWhenImporting      bool
	minimumFreeSpaceWhenImporting        int64
	enableCompletedDownloadHandling      bool
}

type loadedSettings struct {
	naming            organizer.NamingConfig
	tvNaming          domain.TVNamingConfig
	mediaManagement   decision.MediaManagementConfig
	tvMediaManagement tvMediaManagementSettings
	hardlinkEnabled   bool
	recycleBinPath    string
	delayProfiles     []decision.DelayProfile
	releaseProfiles   []decision.ReleaseProfile
}

func (s *Service) loadMovies(ctx context.Context) ([]domain.Movie, map[int64]domain.Movie, map[int64]domain.MovieFile, error) {
	q := s.store.ReadQueries()
	rows, err := q.ListMovies(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list movies: %w", err)
	}
	altRows, err := q.ListAllMovieAltTitles(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list movie alt titles: %w", err)
	}
	tagRows, err := q.ListAllMovieTags(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list movie tags: %w", err)
	}
	fileRows, err := q.ListMovieFiles(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list movie files: %w", err)
	}

	altsByMovie := make(map[int64][]domain.MovieAltTitle)
	for _, at := range altRows {
		altsByMovie[at.MovieID] = append(altsByMovie[at.MovieID], domain.MovieAltTitle{
			ID:         at.ID,
			MovieID:    at.MovieID,
			SourceType: domain.AltTitleSource(at.SourceType),
			Title:      at.Title,
			CleanTitle: at.CleanTitle,
		})
	}

	tagsByMovie := make(map[int64][]int64)
	for _, mt := range tagRows {
		tagsByMovie[mt.MovieID] = append(tagsByMovie[mt.MovieID], mt.TagID)
	}

	filesByMovie := make(map[int64]domain.MovieFile)
	for _, fr := range fileRows {
		mf, convErr := movieFileFromSQLC(fr)
		if convErr != nil {
			return nil, nil, nil, convErr
		}
		filesByMovie[mf.MovieID] = mf
	}

	movies := make([]domain.Movie, 0, len(rows))
	movieByID := make(map[int64]domain.Movie, len(rows))
	for _, row := range rows {
		m := movieFromSQLC(row)
		if alts := altsByMovie[row.ID]; len(alts) > 0 {
			m.AlternateTitles = alts
		}
		if tags := tagsByMovie[row.ID]; len(tags) > 0 {
			m.Tags = tags
		}
		if mf, ok := filesByMovie[row.ID]; ok {
			fid := mf.ID
			m.MovieFileID = &fid
		}
		movies = append(movies, m)
		movieByID[m.ID] = m
	}

	return movies, movieByID, filesByMovie, nil
}

func (s *Service) loadMoviesForTitleMatching(ctx context.Context) ([]domain.Movie, error) {
	q := s.store.ReadQueries()
	rows, err := q.ListMovies(ctx)
	if err != nil {
		return nil, fmt.Errorf("list movies: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	altRows, err := q.ListAllMovieAltTitles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list movie alt titles: %w", err)
	}
	altsByMovie := make(map[int64][]domain.MovieAltTitle)
	for _, at := range altRows {
		altsByMovie[at.MovieID] = append(altsByMovie[at.MovieID], domain.MovieAltTitle{
			ID:         at.ID,
			MovieID:    at.MovieID,
			SourceType: domain.AltTitleSource(at.SourceType),
			Title:      at.Title,
			CleanTitle: at.CleanTitle,
		})
	}
	movies := make([]domain.Movie, 0, len(rows))
	for _, row := range rows {
		m := movieFromSQLC(row)
		if alts := altsByMovie[row.ID]; len(alts) > 0 {
			m.AlternateTitles = alts
		}
		movies = append(movies, m)
	}
	return movies, nil
}

func (s *Service) loadQualityProfiles(ctx context.Context) (map[int64]domain.QualityProfile, error) {
	rows, err := s.store.ReadQueries().ListQualityProfiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list quality profiles: %w", err)
	}
	out := make(map[int64]domain.QualityProfile, len(rows))
	for _, r := range rows {
		var items []domain.QualityProfileItem
		if strings.TrimSpace(r.ItemsJson) != "" {
			if err := json.Unmarshal([]byte(r.ItemsJson), &items); err != nil {
				return nil, fmt.Errorf("unmarshal quality profile %d items: %w", r.ID, err)
			}
		}
		var formatItems []domain.ProfileFormatItem
		if strings.TrimSpace(r.FormatItemsJson) != "" {
			if err := json.Unmarshal([]byte(r.FormatItemsJson), &formatItems); err != nil {
				return nil, fmt.Errorf("unmarshal quality profile %d format_items: %w", r.ID, err)
			}
		}
		lang, ok := domain.LanguageByID(int(r.LanguageID))
		if !ok {
			lang = domain.LanguageAny
		}
		out[r.ID] = domain.QualityProfile{
			ID:                    r.ID,
			Name:                  r.Name,
			UpgradeAllowed:        r.UpgradeAllowed != 0,
			Cutoff:                int(r.Cutoff),
			Items:                 items,
			MinFormatScore:        int(r.MinFormatScore),
			CutoffFormatScore:     int(r.CutoffFormatScore),
			MinUpgradeFormatScore: int(r.MinUpgradeFormatScore),
			FormatItems:           formatItems,
			Language:              lang,
		}
	}
	return out, nil
}

func (s *Service) loadQualityDefinitions(ctx context.Context) (map[int]domain.QualityDefinition, error) {
	out := make(map[int]domain.QualityDefinition)
	for _, qd := range domain.DefaultQualityDefinitions() {
		out[qd.Quality.ID] = qd
	}
	rows, err := s.store.ReadQueries().ListQualityDefinitions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list quality definitions: %w", err)
	}
	for _, r := range rows {
		q, ok := domain.QualityByID(int(r.QualityID))
		if !ok {
			q = domain.Quality{ID: int(r.QualityID), Name: r.Title}
		}
		var maxPtr, prefPtr *float64
		if r.MaxSize.Valid {
			v := r.MaxSize.Float64
			maxPtr = &v
		}
		if r.PreferredSize.Valid {
			v := r.PreferredSize.Float64
			prefPtr = &v
		}
		out[int(r.QualityID)] = domain.QualityDefinition{
			ID:            r.ID,
			Quality:       q,
			Title:         r.Title,
			GroupName:     r.GroupName,
			Weight:        int(r.Weight),
			MinSize:       r.MinSize,
			MaxSize:       maxPtr,
			PreferredSize: prefPtr,
		}
	}
	return out, nil
}

func (s *Service) loadCustomFormats(ctx context.Context) ([]domain.CustomFormat, error) {
	return s.loadCustomFormatsByMediaType(ctx, domain.MediaTypeMovie)
}

func (s *Service) loadCustomFormatsByMediaType(ctx context.Context, mediaType domain.MediaType) ([]domain.CustomFormat, error) {
	rows, err := s.store.ReadQueries().ListCustomFormatsByMediaType(ctx, string(mediaType))
	if err != nil {
		return nil, fmt.Errorf("list %s custom formats: %w", mediaType, err)
	}
	out := make([]domain.CustomFormat, 0, len(rows))
	for _, r := range rows {
		var specs []domain.CustomFormatSpecification
		if strings.TrimSpace(r.SpecificationsJson) != "" {
			if err := json.Unmarshal([]byte(r.SpecificationsJson), &specs); err != nil {
				return nil, fmt.Errorf("unmarshal custom format %d specs: %w", r.ID, err)
			}
		}
		out = append(out, domain.CustomFormat{
			ID:                              r.ID,
			Name:                            r.Name,
			IncludeCustomFormatWhenRenaming: r.IncludeCustomFormatWhenRenaming != 0,
			Specifications:                  specs,
		})
	}
	return out, nil
}

func (s *Service) loadIndexers(ctx context.Context) ([]domain.IndexerConfig, map[int64]domain.IndexerConfig, error) {
	rows, err := s.store.ReadQueries().ListIndexers(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list indexers: %w", err)
	}
	list := make([]domain.IndexerConfig, 0, len(rows))
	byID := make(map[int64]domain.IndexerConfig, len(rows))
	for _, r := range rows {
		kind := domain.IndexerKind(r.Kind)
		settings, serr := domain.UnmarshalIndexerSettings(kind, []byte(r.SettingsJson))
		if serr != nil {
			return nil, nil, fmt.Errorf("unmarshal indexer %d settings: %w", r.ID, serr)
		}
		tags, terr := decodeInt64Slice(r.TagsJson)
		if terr != nil {
			return nil, nil, fmt.Errorf("unmarshal indexer %d tags: %w", r.ID, terr)
		}
		cfg := domain.IndexerConfig{
			ID:                      r.ID,
			Kind:                    kind,
			Name:                    r.Name,
			Enabled:                 r.Enabled != 0,
			EnableRSS:               r.EnableRss != 0,
			EnableAutomaticSearch:   r.EnableAutomaticSearch != 0,
			EnableInteractiveSearch: r.EnableInteractiveSearch != 0,
			Priority:                int(r.Priority),
			Tags:                    tags,
			Settings:                settings,
		}
		list = append(list, cfg)
		byID[cfg.ID] = cfg
	}
	return list, byID, nil
}

func (s *Service) loadDownloadClientEntries(ctx context.Context) ([]downloadClientEntry, error) {
	rows, err := s.store.ReadQueries().ListDownloadClients(ctx)
	if err != nil {
		return nil, fmt.Errorf("list download clients: %w", err)
	}
	out := make([]downloadClientEntry, 0, len(rows))
	for _, r := range rows {
		entry, cerr := downloadClientEntryFromSQLC(r)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, entry)
	}
	return out, nil
}

type blocklistMetadata struct {
	sourceTitle string
	quality     domain.QualityModel
	languages   []domain.Language
	indexerName string
	infoHash    string
	pubDateNull sql.NullString
}

func buildBlocklistMetadata(
	downloadID, title string,
	protocol domain.Protocol,
	indexerName string,
	trackedQuality *domain.QualityModel,
	dlHistory []domain.HistoryEvent,
) blocklistMetadata {
	sourceTitle := strings.TrimSpace(title)
	quality := parser.ParseQuality(sourceTitle)
	if trackedQuality != nil && trackedQuality.Quality.ID != 0 {
		quality = *trackedQuality
	}
	langs := parser.ParseLanguages(sourceTitle)
	var infoHash string
	var pubDateNull sql.NullString

	if grabbed := latestHistoryEventOfType(dlHistory, domain.HistoryEventGrabbed); grabbed != nil {
		if strings.TrimSpace(grabbed.SourceTitle) != "" {
			sourceTitle = grabbed.SourceTitle
		}
		if grabbed.Quality.Quality.ID != 0 {
			quality = grabbed.Quality
		}
		if len(grabbed.Languages) > 0 {
			langs = grabbed.Languages
		}
		if idx := grabbed.Data["indexer"]; idx != "" {
			indexerName = idx
		}
		if h := grabbed.Data["torrentInfoHash"]; h != "" {
			infoHash = strings.ToUpper(h)
		}
		if pd := strings.TrimSpace(grabbed.Data["publishedDate"]); pd != "" {
			pubDateNull = sql.NullString{String: pd, Valid: true}
		}
	}

	if infoHash == "" && protocol == domain.ProtocolTorrent && isHexHash(downloadID) {
		infoHash = strings.ToUpper(strings.TrimSpace(downloadID))
	}
	if len(langs) == 0 {
		langs = []domain.Language{domain.LanguageUnknown}
	}
	if sourceTitle == "" {
		sourceTitle = downloadID
	}

	return blocklistMetadata{
		sourceTitle: sourceTitle,
		quality:     quality,
		languages:   langs,
		indexerName: indexerName,
		infoHash:    infoHash,
		pubDateNull: pubDateNull,
	}
}

func (s *Service) loadNotifications(ctx context.Context) ([]domain.NotificationConfig, error) {
	rows, err := s.store.ReadQueries().ListNotifications(ctx)
	if err != nil {
		return nil, fmt.Errorf("list notifications: %w", err)
	}
	out := make([]domain.NotificationConfig, 0, len(rows))
	for _, r := range rows {
		kind := domain.NotificationKind(r.Kind)
		settings, serr := domain.UnmarshalNotificationSettings(kind, []byte(r.SettingsJson))
		if serr != nil {
			return nil, fmt.Errorf("unmarshal notification %d settings: %w", r.ID, serr)
		}
		var triggers domain.NotificationTriggers
		if strings.TrimSpace(r.TriggersJson) != "" {
			if terr := json.Unmarshal([]byte(r.TriggersJson), &triggers); terr != nil {
				return nil, fmt.Errorf("unmarshal notification %d triggers: %w", r.ID, terr)
			}
		}
		tags, terr := decodeInt64Slice(r.TagsJson)
		if terr != nil {
			return nil, fmt.Errorf("unmarshal notification %d tags: %w", r.ID, terr)
		}
		out = append(out, domain.NotificationConfig{
			ID:         r.ID,
			Kind:       kind,
			Name:       r.Name,
			Enabled:    r.Enabled != 0,
			MediaScope: domain.MediaType(r.MediaScope),
			Triggers:   triggers,
			Tags:       tags,
			Settings:   settings,
		})
	}
	return out, nil
}

func (s *Service) loadBlocklist(ctx context.Context) ([]domain.BlocklistItem, error) {
	const maxBlocklistLoad = 10000
	rows, err := s.store.ReadQueries().ListBlocklist(ctx, sqlc.ListBlocklistParams{
		Limit:  maxBlocklistLoad,
		Offset: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("list blocklist: %w", err)
	}
	out := make([]domain.BlocklistItem, 0, len(rows))
	for _, r := range rows {
		var quality domain.QualityModel
		if strings.TrimSpace(r.QualityJson) != "" {
			if err := json.Unmarshal([]byte(r.QualityJson), &quality); err != nil {
				return nil, fmt.Errorf("unmarshal blocklist %d quality: %w", r.ID, err)
			}
		}
		var langs []domain.Language
		if strings.TrimSpace(r.LanguagesJson) != "" {
			if err := json.Unmarshal([]byte(r.LanguagesJson), &langs); err != nil {
				return nil, fmt.Errorf("unmarshal blocklist %d languages: %w", r.ID, err)
			}
		}
		var pubDate *time.Time
		if r.PublishedDate.Valid && strings.TrimSpace(r.PublishedDate.String) != "" {
			if t, perr := parseTimestamp(r.PublishedDate.String); perr == nil {
				pubDate = &t
			}
		}
		dt, _ := parseTimestamp(r.Date)
		out = append(out, domain.BlocklistItem{
			ID:              r.ID,
			MovieID:         r.MovieID,
			SourceTitle:     r.SourceTitle,
			Quality:         quality,
			Languages:       langs,
			Protocol:        domain.Protocol(r.Protocol),
			Indexer:         r.Indexer,
			IndexerFlags:    domain.IndexerFlag(r.IndexerFlags),
			TorrentInfoHash: r.TorrentInfohash,
			Message:         r.Message,
			PublishedDate:   pubDate,
			Date:            dt,
		})
	}
	return out, nil
}

func (s *Service) loadRemotePathMappings(ctx context.Context) ([]domain.RemotePathMapping, error) {
	rows, err := s.store.ReadQueries().ListRemotePathMappings(ctx)
	if err != nil {
		return nil, fmt.Errorf("list remote path mappings: %w", err)
	}
	out := make([]domain.RemotePathMapping, 0, len(rows))
	for _, r := range rows {
		out = append(out, domain.RemotePathMapping{
			ID:         r.ID,
			Host:       r.Host,
			RemotePath: r.RemotePath,
			LocalPath:  r.LocalPath,
		})
	}
	return out, nil
}

func (s *Service) loadRootFolders(ctx context.Context) ([]string, error) {
	rows, err := s.store.ReadQueries().ListRootFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list root folders: %w", err)
	}
	seen := make(map[string]struct{})
	var roots []string
	add := func(p string) {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			return
		}
		cleaned := filepath.Clean(trimmed)
		if _, ok := seen[cleaned]; ok {
			return
		}
		seen[cleaned] = struct{}{}
		roots = append(roots, cleaned)
	}
	for _, r := range rows {
		add(r.Path)
	}
	for _, p := range s.rootFolders {
		add(p)
	}
	return roots, nil
}

func (s *Service) loadSettings(ctx context.Context) (loadedSettings, error) {
	out := loadedSettings{
		naming:          organizer.DefaultNamingConfig(),
		tvNaming:        domain.DefaultTVNamingConfig(),
		mediaManagement: decision.DefaultMediaManagementConfig(),
		hardlinkEnabled: true,
	}

	q := s.store.ReadQueries()
	if row, err := q.GetSetting(ctx, "naming"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &out.naming); uerr != nil {
			return out, fmt.Errorf("unmarshal naming setting: %w", uerr)
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get naming setting: %w", err)
	}

	if row, err := q.GetSetting(ctx, "tv_naming"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &out.tvNaming); uerr != nil {
			return out, fmt.Errorf("unmarshal tv_naming setting: %w", uerr)
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get tv_naming setting: %w", err)
	}

	if row, err := q.GetSetting(ctx, "mediamanagement"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		stored := mediaManagementStored{
			MediaManagementConfig: out.mediaManagement,
		}
		if uerr := json.Unmarshal([]byte(row.ValueJson), &stored); uerr != nil {
			return out, fmt.Errorf("unmarshal mediamanagement setting: %w", uerr)
		}
		out.mediaManagement = stored.MediaManagementConfig
		if stored.HardlinkEnabled != nil {
			out.hardlinkEnabled = *stored.HardlinkEnabled
		} else if stored.CopyUsingHardlinks != nil {
			out.hardlinkEnabled = *stored.CopyUsingHardlinks
		} else if stored.UseHardlinks != nil {
			out.hardlinkEnabled = *stored.UseHardlinks
		}
		if strings.TrimSpace(stored.RecycleBinPath) != "" {
			out.recycleBinPath = strings.TrimSpace(stored.RecycleBinPath)
		} else if strings.TrimSpace(stored.RecycleBin) != "" {
			out.recycleBinPath = strings.TrimSpace(stored.RecycleBin)
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get mediamanagement setting: %w", err)
	}

	out.tvMediaManagement = tvMediaManagementSettings{
		downloadPropersAndRepacks:       decision.ProperDownloadPreferAndUpgrade,
		seasonPackUpgrade:               decision.SeasonPackUpgradeAll,
		seasonPackUpgradeThreshold:      100.0,
		hardlinkEnabled:                 true,
		minimumFreeSpaceWhenImporting:   100,
		enableCompletedDownloadHandling: out.mediaManagement.EnableCompletedDownloadHandling,
		// Before TV had its own setting, TV imports used the shared recycle
		// bin. Keep using it until the TV setting is saved explicitly.
		recycleBinPath: out.recycleBinPath,
	}

	if row, err := q.GetSetting(ctx, "tv_mediamanagement"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		var stored tvMediaManagementStored
		if uerr := json.Unmarshal([]byte(row.ValueJson), &stored); uerr != nil {
			return out, fmt.Errorf("unmarshal tv_mediamanagement setting: %w", uerr)
		}
		if stored.HardlinkEnabled != nil {
			out.tvMediaManagement.hardlinkEnabled = *stored.HardlinkEnabled
		} else if stored.CopyUsingHardlinks != nil {
			out.tvMediaManagement.hardlinkEnabled = *stored.CopyUsingHardlinks
		} else if stored.UseHardlinks != nil {
			out.tvMediaManagement.hardlinkEnabled = *stored.UseHardlinks
		}
		if stored.RecycleBinPath != nil {
			out.tvMediaManagement.recycleBinPath = strings.TrimSpace(*stored.RecycleBinPath)
		} else if stored.RecycleBin != nil {
			out.tvMediaManagement.recycleBinPath = strings.TrimSpace(*stored.RecycleBin)
		}
		if stored.ImportExtraFiles != nil {
			out.tvMediaManagement.importExtraFiles = *stored.ImportExtraFiles
		}
		if out.tvMediaManagement.importExtraFiles {
			extensions := "srt"
			if stored.ExtraFileExtensions != nil {
				extensions = *stored.ExtraFileExtensions
			}
			out.tvMediaManagement.extraFileExtensions = parseExtraFileExtensions(extensions)
		}
		if stored.DownloadPropersAndRepacks != nil && strings.TrimSpace(*stored.DownloadPropersAndRepacks) != "" {
			out.tvMediaManagement.downloadPropersAndRepacks = decision.ProperDownloadType(strings.TrimSpace(*stored.DownloadPropersAndRepacks))
		}
		if stored.SeasonPackUpgrade != nil && strings.TrimSpace(*stored.SeasonPackUpgrade) != "" {
			out.tvMediaManagement.seasonPackUpgrade = parseSeasonPackUpgradeType(*stored.SeasonPackUpgrade)
		}
		if stored.SeasonPackUpgradeThreshold != nil {
			out.tvMediaManagement.seasonPackUpgradeThreshold = *stored.SeasonPackUpgradeThreshold
		}
		if stored.AutoUnmonitorPreviouslyDownloadedEpisodes != nil {
			out.tvMediaManagement.autoUnmonitorPreviouslyDownloadedEps = *stored.AutoUnmonitorPreviouslyDownloadedEpisodes
		}
		if stored.SkipFreeSpaceCheckWhenGrabbing != nil {
			out.tvMediaManagement.skipFreeSpaceCheckWhenGrabbing = *stored.SkipFreeSpaceCheckWhenGrabbing
		}
		if stored.SkipFreeSpaceCheckWhenImporting != nil {
			out.tvMediaManagement.skipFreeSpaceCheckWhenImporting = *stored.SkipFreeSpaceCheckWhenImporting
		}
		if stored.MinimumFreeSpaceWhenImporting != nil {
			out.tvMediaManagement.minimumFreeSpaceWhenImporting = *stored.MinimumFreeSpaceWhenImporting
		}
		if stored.EnableCompletedDownloadHandling != nil {
			out.tvMediaManagement.enableCompletedDownloadHandling = *stored.EnableCompletedDownloadHandling
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get tv_mediamanagement setting: %w", err)
	}

	if row, err := q.GetSetting(ctx, "delay_profiles"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &out.delayProfiles); uerr != nil {
			return out, fmt.Errorf("unmarshal delay_profiles setting: %w", uerr)
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get delay_profiles setting: %w", err)
	}

	if row, err := q.GetSetting(ctx, "release_profiles"); err == nil && strings.TrimSpace(row.ValueJson) != "" {
		if uerr := json.Unmarshal([]byte(row.ValueJson), &out.releaseProfiles); uerr != nil {
			return out, fmt.Errorf("unmarshal release_profiles setting: %w", uerr)
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("get release_profiles setting: %w", err)
	}

	return out, nil
}

func parseExtraFileExtensions(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n'
	})
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		norm := strings.ToLower(strings.TrimSpace(p))
		if norm == "" {
			continue
		}
		if !strings.HasPrefix(norm, ".") {
			norm = "." + norm
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

func parseSeasonPackUpgradeType(raw string) decision.SeasonPackUpgradeType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "any":
		return decision.SeasonPackUpgradeAny
	case "threshold":
		return decision.SeasonPackUpgradeThreshold
	default:
		return decision.SeasonPackUpgradeAll
	}
}

func latestHistoryEventOfType(events []domain.HistoryEvent, eventType domain.HistoryEventType) *domain.HistoryEvent {
	var latest *domain.HistoryEvent
	for i := range events {
		if events[i].EventType != eventType {
			continue
		}
		if latest == nil || events[i].Date.After(latest.Date) {
			latest = &events[i]
		}
	}
	return latest
}

type downloadClientEntry struct {
	cfg           domain.DownloadClientConfig
	movieCategory string
	tvCategory    string
}

func (s *Service) loadAllSeries(ctx context.Context) (map[int64]domain.Series, []domain.Series, error) {
	q := s.store.ReadQueries()
	rows, err := q.ListSeries(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list series: %w", err)
	}
	if len(rows) == 0 {
		return map[int64]domain.Series{}, []domain.Series{}, nil
	}

	seasonRows, err := q.ListAllSeasons(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list series seasons: %w", err)
	}
	seasonsBySeries := make(map[int64][]domain.Season)
	for _, sr := range seasonRows {
		seasonsBySeries[sr.SeriesID] = append(seasonsBySeries[sr.SeriesID], domain.Season{
			ID:           sr.ID,
			SeriesID:     sr.SeriesID,
			SeasonNumber: int(sr.SeasonNumber),
			Monitored:    sr.Monitored != 0,
		})
	}

	altRows, err := q.ListAllSeriesAltTitles(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list series alt titles: %w", err)
	}
	altsBySeries := make(map[int64][]domain.SeriesAltTitle)
	for _, at := range altRows {
		var seasonNum, sceneSeasonNum *int
		if at.SeasonNumber.Valid {
			v := int(at.SeasonNumber.Int64)
			seasonNum = &v
		}
		if at.SceneSeasonNumber.Valid {
			v := int(at.SceneSeasonNumber.Int64)
			sceneSeasonNum = &v
		}
		altsBySeries[at.SeriesID] = append(altsBySeries[at.SeriesID], domain.SeriesAltTitle{
			ID:                at.ID,
			SeriesID:          at.SeriesID,
			Title:             at.Title,
			CleanTitle:        at.CleanTitle,
			SeasonNumber:      seasonNum,
			SceneSeasonNumber: sceneSeasonNum,
		})
	}

	tagRows, err := q.ListAllSeriesTags(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list series tags: %w", err)
	}
	tagsBySeries := make(map[int64][]int64)
	for _, st := range tagRows {
		tagsBySeries[st.SeriesID] = append(tagsBySeries[st.SeriesID], st.TagID)
	}

	list := make([]domain.Series, 0, len(rows))
	byID := make(map[int64]domain.Series, len(rows))
	for _, row := range rows {
		ser, cerr := seriesFromSQLC(row)
		if cerr != nil {
			return nil, nil, cerr
		}
		if seasons := seasonsBySeries[row.ID]; len(seasons) > 0 {
			ser.Seasons = seasons
		}
		if alts := altsBySeries[row.ID]; len(alts) > 0 {
			ser.AlternateTitles = alts
		}
		if tags := tagsBySeries[row.ID]; len(tags) > 0 {
			ser.Tags = tags
		}
		list = append(list, ser)
		byID[ser.ID] = ser
	}
	return byID, list, nil
}

func (s *Service) loadSeriesForTitleMatching(ctx context.Context) (map[int64]domain.Series, []domain.Series, error) {
	q := s.store.ReadQueries()
	rows, err := q.ListSeries(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list series: %w", err)
	}
	if len(rows) == 0 {
		return map[int64]domain.Series{}, []domain.Series{}, nil
	}

	altRows, err := q.ListAllSeriesAltTitles(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list series alt titles: %w", err)
	}
	altsBySeries := make(map[int64][]domain.SeriesAltTitle)
	for _, at := range altRows {
		var seasonNum, sceneSeasonNum *int
		if at.SeasonNumber.Valid {
			v := int(at.SeasonNumber.Int64)
			seasonNum = &v
		}
		if at.SceneSeasonNumber.Valid {
			v := int(at.SceneSeasonNumber.Int64)
			sceneSeasonNum = &v
		}
		altsBySeries[at.SeriesID] = append(altsBySeries[at.SeriesID], domain.SeriesAltTitle{
			ID:                at.ID,
			SeriesID:          at.SeriesID,
			Title:             at.Title,
			CleanTitle:        at.CleanTitle,
			SeasonNumber:      seasonNum,
			SceneSeasonNumber: sceneSeasonNum,
		})
	}

	list := make([]domain.Series, 0, len(rows))
	byID := make(map[int64]domain.Series, len(rows))
	for _, row := range rows {
		ser, cerr := seriesFromSQLC(row)
		if cerr != nil {
			return nil, nil, cerr
		}
		if alts := altsBySeries[row.ID]; len(alts) > 0 {
			ser.AlternateTitles = alts
		}
		list = append(list, ser)
		byID[ser.ID] = ser
	}
	return byID, list, nil
}

func (s *Service) loadSeriesBlocklist(ctx context.Context) ([]domain.BlocklistItem, error) {
	const maxBlocklistLoad = 10000
	rows, err := s.store.ReadQueries().ListSeriesBlocklist(ctx, sqlc.ListSeriesBlocklistParams{
		Limit:  maxBlocklistLoad,
		Offset: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("list series blocklist: %w", err)
	}
	out := make([]domain.BlocklistItem, 0, len(rows))
	for _, r := range rows {
		var quality domain.QualityModel
		if strings.TrimSpace(r.QualityJson) != "" {
			if err := json.Unmarshal([]byte(r.QualityJson), &quality); err != nil {
				return nil, fmt.Errorf("unmarshal series blocklist %d quality: %w", r.ID, err)
			}
		}
		var langs []domain.Language
		if strings.TrimSpace(r.LanguagesJson) != "" {
			if err := json.Unmarshal([]byte(r.LanguagesJson), &langs); err != nil {
				return nil, fmt.Errorf("unmarshal series blocklist %d languages: %w", r.ID, err)
			}
		}
		var pubDate *time.Time
		if r.PublishedDate.Valid && strings.TrimSpace(r.PublishedDate.String) != "" {
			if t, perr := parseTimestamp(r.PublishedDate.String); perr == nil {
				pubDate = &t
			}
		}
		dt, _ := parseTimestamp(r.Date)
		out = append(out, domain.BlocklistItem{
			ID: r.ID,
			// EpisodeBlocklistSpecification filters by MovieID == remote.Series.ID.
			MovieID:         r.SeriesID,
			SourceTitle:     r.SourceTitle,
			Quality:         quality,
			Languages:       langs,
			Protocol:        domain.Protocol(r.Protocol),
			Indexer:         r.Indexer,
			IndexerFlags:    domain.IndexerFlag(r.IndexerFlags),
			TorrentInfoHash: r.TorrentInfohash,
			Message:         r.Message,
			PublishedDate:   pubDate,
			Date:            dt,
		})
	}
	return out, nil
}

func (s *Service) loadIndexerProxies(ctx context.Context) ([]domain.IndexerProxyConfig, error) {
	rows, err := s.store.ReadQueries().ListIndexerProxies(ctx)
	if err != nil {
		return nil, fmt.Errorf("list indexer proxies: %w", err)
	}
	out := make([]domain.IndexerProxyConfig, 0, len(rows))
	for _, r := range rows {
		var settings struct {
			Host           string `json:"host"`
			Port           int    `json:"port"`
			Username       string `json:"username"`
			Password       string `json:"password"`
			RequestTimeout int    `json:"requestTimeout"`
		}
		if strings.TrimSpace(r.SettingsJson) != "" {
			if uerr := json.Unmarshal([]byte(r.SettingsJson), &settings); uerr != nil {
				return nil, fmt.Errorf("unmarshal indexer proxy %d settings: %w", r.ID, uerr)
			}
		}
		tags, terr := decodeInt64Slice(r.TagsJson)
		if terr != nil {
			return nil, fmt.Errorf("unmarshal indexer proxy %d tags: %w", r.ID, terr)
		}
		out = append(out, domain.IndexerProxyConfig{
			ID:             r.ID,
			Kind:           domain.IndexerProxyKind(r.Kind),
			Name:           r.Name,
			Host:           settings.Host,
			Port:           settings.Port,
			Username:       settings.Username,
			Password:       settings.Password,
			RequestTimeout: settings.RequestTimeout,
			Tags:           tags,
		})
	}
	return out, nil
}

func (s *Service) loadSeriesRootFolders(ctx context.Context, series domain.Series) ([]string, error) {
	rows, err := s.store.ReadQueries().ListRootFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list root folders: %w", err)
	}
	seenSeries := make(map[string]struct{})
	seenAll := make(map[string]struct{})
	var seriesRoots, allRoots []string
	add := func(dst *[]string, seen map[string]struct{}, p string) {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			return
		}
		cleaned := filepath.Clean(trimmed)
		if _, ok := seen[cleaned]; ok {
			return
		}
		seen[cleaned] = struct{}{}
		*dst = append(*dst, cleaned)
	}
	for _, r := range rows {
		add(&allRoots, seenAll, r.Path)
		if strings.EqualFold(r.MediaType, string(domain.MediaTypeSeries)) {
			add(&seriesRoots, seenSeries, r.Path)
		}
	}
	for _, p := range s.rootFolders {
		add(&allRoots, seenAll, p)
		add(&seriesRoots, seenSeries, p)
	}
	if len(seriesRoots) > 0 {
		return seriesRoots, nil
	}
	if strings.TrimSpace(series.RootFolderPath) != "" {
		add(&allRoots, seenAll, series.RootFolderPath)
	}
	return allRoots, nil
}
