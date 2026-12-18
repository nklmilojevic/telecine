package subtitle

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const (
	subtitleSettingsKey = "subtitles"
	secretMask          = "********"
	maxWantedPerRun     = 50
	DefaultPageSize     = 25
	MaxPageSize         = 200
	wantedCacheTTL      = 30 * time.Second
)

// NormalizePageParams clamps subtitle paging arguments into safe bounds.
func NormalizePageParams(page, pageSize int) (int, int) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	if pageSize > MaxPageSize {
		pageSize = MaxPageSize
	}
	return page, pageSize
}

func pageOffset(page, pageSize int) (int64, bool) {
	if page <= 1 {
		return 0, true
	}
	pMinus1 := int64(page - 1)
	ps := int64(pageSize)
	if pMinus1 > math.MaxInt64/ps {
		return 0, false
	}
	return pMinus1 * ps, true
}

// EventPublisher optionally broadcasts real-time SSE notifications when subtitles change.
type EventPublisher func(eventType string, payload any)

// Service orchestrates subtitle profiles, providers, scanning, searching, downloading, and history.
type cachedProvider struct {
	settingsJSON string
	provider     Provider
}

type cachedWanted struct {
	items     []WantedItem
	fetchedAt time.Time
}

type Service struct {
	store      *store.Store
	httpClient *http.Client
	logger     *slog.Logger
	publish    EventPublisher
	fs         fsjournal.FS

	mu          sync.Mutex
	cacheEpoch  uint64
	providers   map[ProviderKind]cachedProvider
	wantedEpoch uint64
	wantedCache map[string]cachedWanted
}

// NewService constructs a subtitle Service backed by st.
func NewService(st *store.Store, httpClient *http.Client, logger *slog.Logger, publish EventPublisher, opts ...Option) *Service {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{
		store:       st,
		httpClient:  httpClient,
		logger:      logger,
		publish:     publish,
		fs:          fsjournal.OS{},
		providers:   make(map[ProviderKind]cachedProvider),
		wantedCache: make(map[string]cachedWanted),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// ResetProviderCache clears cached provider clients and wanted snapshots so newly migrated
// credentials, profiles, and assignments take effect immediately.
func (s *Service) ResetProviderCache() {
	s.mu.Lock()
	s.cacheEpoch++
	clear(s.providers)
	s.wantedEpoch++
	clear(s.wantedCache)
	s.mu.Unlock()
}

// InvalidateWantedCache clears cached wanted subtitle snapshots.
func (s *Service) InvalidateWantedCache() {
	s.mu.Lock()
	s.wantedEpoch++
	clear(s.wantedCache)
	s.mu.Unlock()
}

// SeedDefaults ensures at least one default language profile and all 3 supported provider rows exist.
func (s *Service) SeedDefaults(ctx context.Context) error {
	profiles, err := s.store.ReadQueries().ListSubtitleProfiles(ctx)
	if err != nil {
		return fmt.Errorf("list subtitle profiles: %w", err)
	}
	if len(profiles) == 0 {
		defaultProfile, err := s.CreateProfile(ctx, Profile{
			Name: "English",
			Items: []LanguageItem{
				{Code2: "en", Name: "English", Forced: false, HI: false},
			},
			MustContain:    []string{},
			MustNotContain: []string{},
		})
		if err != nil {
			return fmt.Errorf("seed default subtitle profile: %w", err)
		}
		// If no subtitle settings row exists yet, bind default profiles to the seeded English profile.
		if _, err := s.store.ReadQueries().GetSetting(ctx, subtitleSettingsKey); errors.Is(err, sql.ErrNoRows) {
			cfg := DefaultSettings()
			cfg.DefaultMovieProfileID = defaultProfile.ID
			cfg.DefaultSeriesProfileID = defaultProfile.ID
			if _, err := s.SaveSettings(ctx, cfg); err != nil {
				return fmt.Errorf("seed default subtitle settings: %w", err)
			}
		}
	}

	type seedDef struct {
		kind     ProviderKind
		enabled  bool
		priority int64
		settings any
	}
	seeds := []seedDef{
		{
			kind:     ProviderKindOpenSubtitles,
			enabled:  false,
			priority: 1,
			settings: OpenSubtitlesSettings{UseHash: true, IncludeAITranslated: false, IncludeMachineTranslated: false},
		},
		{
			kind:     ProviderKindGestdown,
			enabled:  true,
			priority: 2,
			settings: GestdownSettings{},
		},
		{
			kind:     ProviderKindTVSubtitles,
			enabled:  true,
			priority: 3,
			settings: TVSubtitlesSettings{},
		},
	}

	for _, sd := range seeds {
		if _, err := s.store.ReadQueries().GetSubtitleProviderByKind(ctx, string(sd.kind)); err == nil {
			continue
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check subtitle provider %s: %w", sd.kind, err)
		}
		name, _, _, _ := providerMetadata(sd.kind)
		raw, err := json.Marshal(sd.settings)
		if err != nil {
			return err
		}
		enabledInt := int64(0)
		if sd.enabled {
			enabledInt = 1
		}
		if _, err := s.store.WriteQueries().UpsertSubtitleProvider(ctx, sqlc.UpsertSubtitleProviderParams{
			Kind:         string(sd.kind),
			Name:         name,
			Enabled:      enabledInt,
			Priority:     sd.priority,
			SettingsJson: string(raw),
		}); err != nil {
			return fmt.Errorf("seed subtitle provider %s: %w", sd.kind, err)
		}
	}
	return nil
}

// GetSettings loads global subtitle preferences from the settings table.
func (s *Service) GetSettings(ctx context.Context) (Settings, error) {
	cfg := DefaultSettings()
	row, err := s.store.ReadQueries().GetSetting(ctx, subtitleSettingsKey)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, fmt.Errorf("load subtitle settings: %w", err)
	}
	if strings.TrimSpace(row.ValueJson) != "" {
		if err := json.Unmarshal([]byte(row.ValueJson), &cfg); err != nil {
			return DefaultSettings(), fmt.Errorf("decode subtitle settings: %w", err)
		}
	}
	return cfg, nil
}

// SaveSettings persists global subtitle preferences.
func (s *Service) SaveSettings(ctx context.Context, cfg Settings) (Settings, error) {
	if cfg.MinScoreMovie < 0 {
		cfg.MinScoreMovie = 0
	}
	if cfg.MinScoreMovie > 100 {
		cfg.MinScoreMovie = 100
	}
	if cfg.MinScoreEpisode < 0 {
		cfg.MinScoreEpisode = 0
	}
	if cfg.MinScoreEpisode > 100 {
		cfg.MinScoreEpisode = 100
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return cfg, err
	}
	if _, err := s.store.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       subtitleSettingsKey,
		ValueJson: string(raw),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return cfg, fmt.Errorf("save subtitle settings: %w", err)
	}
	s.InvalidateWantedCache()
	return cfg, nil
}

// ListProfiles returns all configured subtitle language profiles.
func (s *Service) ListProfiles(ctx context.Context) ([]Profile, error) {
	rows, err := s.store.ReadQueries().ListSubtitleProfiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("list subtitle profiles: %w", err)
	}
	out := make([]Profile, 0, len(rows))
	for _, r := range rows {
		out = append(out, decodeProfileRow(r))
	}
	return out, nil
}

// GetProfile loads one subtitle profile by ID.
func (s *Service) GetProfile(ctx context.Context, id int64) (Profile, error) {
	row, err := s.store.ReadQueries().GetSubtitleProfile(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Profile{}, ErrNotFound
	}
	if err != nil {
		return Profile{}, fmt.Errorf("get subtitle profile: %w", err)
	}
	return decodeProfileRow(row), nil
}

// CreateProfile creates a new subtitle language profile.
func (s *Service) CreateProfile(ctx context.Context, in Profile) (Profile, error) {
	norm, err := normalizeProfileInput(in)
	if err != nil {
		return Profile{}, err
	}
	itemsJSON, mustJSON, forbidJSON := encodeProfileJSON(norm)
	row, err := s.store.WriteQueries().CreateSubtitleProfile(ctx, sqlc.CreateSubtitleProfileParams{
		Name:               norm.Name,
		ItemsJson:          itemsJSON,
		CutoffCode2:        norm.CutoffCode2,
		MustContainJson:    mustJSON,
		MustNotContainJson: forbidJSON,
	})
	if err != nil {
		return Profile{}, fmt.Errorf("create subtitle profile: %w", err)
	}
	s.InvalidateWantedCache()
	return decodeProfileRow(row), nil
}

// UpdateProfile updates an existing subtitle language profile.
func (s *Service) UpdateProfile(ctx context.Context, id int64, in Profile) (Profile, error) {
	norm, err := normalizeProfileInput(in)
	if err != nil {
		return Profile{}, err
	}
	itemsJSON, mustJSON, forbidJSON := encodeProfileJSON(norm)
	row, err := s.store.WriteQueries().UpdateSubtitleProfile(ctx, sqlc.UpdateSubtitleProfileParams{
		ID:                 id,
		Name:               norm.Name,
		ItemsJson:          itemsJSON,
		CutoffCode2:        norm.CutoffCode2,
		MustContainJson:    mustJSON,
		MustNotContainJson: forbidJSON,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Profile{}, ErrNotFound
	}
	if err != nil {
		return Profile{}, fmt.Errorf("update subtitle profile: %w", err)
	}
	s.InvalidateWantedCache()
	return decodeProfileRow(row), nil
}

// DeleteProfile deletes a subtitle profile by ID.
func (s *Service) DeleteProfile(ctx context.Context, id int64) error {
	if _, err := s.store.ReadQueries().GetSubtitleProfile(ctx, id); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err := s.store.WriteQueries().DeleteSubtitleProfile(ctx, id); err != nil {
		return err
	}
	s.InvalidateWantedCache()
	return nil
}

// ListProviders returns all configured subtitle providers with sensitive credentials masked.
func (s *Service) ListProviders(ctx context.Context) ([]ProviderConfig, error) {
	rows, err := s.store.ReadQueries().ListSubtitleProviders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list subtitle providers: %w", err)
	}
	out := make([]ProviderConfig, 0, len(rows))
	for _, r := range rows {
		out = append(out, maskProviderConfig(decodeProviderRow(r)))
	}
	return out, nil
}

// UpdateProvider persists provider configuration, preserving masked secrets when unchanged.
func (s *Service) UpdateProvider(ctx context.Context, kind ProviderKind, enabled bool, priority int, settingsRaw json.RawMessage) (ProviderConfig, error) {
	if !kind.Valid() {
		return ProviderConfig{}, fmt.Errorf("%w: unknown provider %q", ErrNotFound, kind)
	}

	mergedSettings, err := s.mergeProviderSettings(ctx, kind, settingsRaw)
	if err != nil {
		return ProviderConfig{}, err
	}

	name, _, _, _ := providerMetadata(kind)
	if priority <= 0 {
		priority = 1
	}
	enabledInt := int64(0)
	if enabled {
		enabledInt = 1
	}

	row, err := s.store.WriteQueries().UpsertSubtitleProvider(ctx, sqlc.UpsertSubtitleProviderParams{
		Kind:         string(kind),
		Name:         name,
		Enabled:      enabledInt,
		Priority:     int64(priority),
		SettingsJson: string(mergedSettings),
	})
	if err != nil {
		return ProviderConfig{}, fmt.Errorf("update subtitle provider %s: %w", kind, err)
	}

	s.mu.Lock()
	s.cacheEpoch++
	delete(s.providers, kind)
	s.mu.Unlock()

	return maskProviderConfig(decodeProviderRow(row)), nil
}

// TestProvider verifies connectivity and authentication for kind using optional unsaved settings overrides.
func (s *Service) TestProvider(ctx context.Context, kind ProviderKind, overrideSettings json.RawMessage) error {
	if !kind.Valid() {
		return fmt.Errorf("%w: unknown provider %q", ErrNotFound, kind)
	}
	var merged json.RawMessage
	var err error
	if len(overrideSettings) > 0 && string(overrideSettings) != "null" {
		merged, err = s.mergeProviderSettings(ctx, kind, overrideSettings)
	} else {
		row, getErr := s.store.ReadQueries().GetSubtitleProviderByKind(ctx, string(kind))
		if errors.Is(getErr, sql.ErrNoRows) {
			merged = json.RawMessage(`{}`)
		} else if getErr != nil {
			return fmt.Errorf("load subtitle provider %s: %w", kind, getErr)
		} else {
			merged = json.RawMessage(row.SettingsJson)
		}
	}
	if err != nil {
		return err
	}

	prov, err := s.buildProvider(kind, merged)
	if err != nil {
		return err
	}
	testCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return prov.Test(testCtx)
}

// SetMovieProfile assigns or clears (profileID == 0) a movie's subtitle language profile.
func (s *Service) SetMovieProfile(ctx context.Context, movieID, profileID int64) error {
	if _, err := s.store.ReadQueries().GetMovie(ctx, movieID); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	var val sql.NullInt64
	if profileID > 0 {
		if _, err := s.store.ReadQueries().GetSubtitleProfile(ctx, profileID); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: subtitle profile %d", ErrNotFound, profileID)
		}
		val = sql.NullInt64{Int64: profileID, Valid: true}
	}
	if err := s.store.WriteQueries().UpdateMovieSubtitleProfile(ctx, sqlc.UpdateMovieSubtitleProfileParams{
		ID:                movieID,
		SubtitleProfileID: val,
	}); err != nil {
		return err
	}
	s.InvalidateWantedCache()
	return nil
}

// SetSeriesProfile assigns or clears (profileID == 0) a series' subtitle language profile.
func (s *Service) SetSeriesProfile(ctx context.Context, seriesID, profileID int64) error {
	if _, err := s.store.ReadQueries().GetSeries(ctx, seriesID); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	var val sql.NullInt64
	if profileID > 0 {
		if _, err := s.store.ReadQueries().GetSubtitleProfile(ctx, profileID); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: subtitle profile %d", ErrNotFound, profileID)
		}
		val = sql.NullInt64{Int64: profileID, Valid: true}
	}
	if err := s.store.WriteQueries().UpdateSeriesSubtitleProfile(ctx, sqlc.UpdateSeriesSubtitleProfileParams{
		ID:                seriesID,
		SubtitleProfileID: val,
	}); err != nil {
		return err
	}
	s.InvalidateWantedCache()
	return nil
}

// GetMovieSubtitles scans embedded + sidecar subtitles and computes missing languages for one movie.
func (s *Service) GetMovieSubtitles(ctx context.Context, movieID int64) (MediaSubtitles, error) {
	if movieID <= 0 {
		return MediaSubtitles{}, ErrNotFound
	}
	// A subtitle replacement moves the old file aside before it publishes
	// the new one; the scan waits for it rather than see either half.
	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Movie(movieID))
	if err != nil {
		return MediaSubtitles{}, err
	}
	defer lock.Unlock()
	movie, err := s.store.ReadQueries().GetMovie(ctx, movieID)
	if errors.Is(err, sql.ErrNoRows) {
		return MediaSubtitles{}, ErrNotFound
	}
	if err != nil {
		return MediaSubtitles{}, fmt.Errorf("load movie %d: %w", movieID, err)
	}
	if err := s.settleBeforeScan(ctx, lock); err != nil {
		return MediaSubtitles{}, err
	}
	cfg, err := s.GetSettings(ctx)
	if err != nil {
		return MediaSubtitles{}, err
	}

	var videoPath string
	var mediaInfo *domain.MediaInfo
	if mf, err := s.store.ReadQueries().GetMovieFileByMovieID(ctx, movieID); err == nil {
		videoPath = resolveMediaFilePath(movie.Path, mf.Path, mf.RelativePath)
		mediaInfo = parseMediaInfoJSON(mf.MediaInfoJson)
	}

	profile, hasProfile := s.resolveEffectiveProfile(ctx, movie.SubtitleProfileID, cfg.DefaultMovieProfileID)
	existing := ScanVideoSubtitles(videoPath, mediaInfo, cfg)
	missing := []LanguageItem{}
	if hasProfile && videoPath != "" {
		missing = ComputeMissingLanguages(profile, existing)
	}

	return MediaSubtitles{
		MediaType:   domain.MediaTypeMovie,
		MovieID:     movie.ID,
		Title:       movie.Title,
		VideoPath:   videoPath,
		ProfileID:   profile.ID,
		ProfileName: profile.Name,
		Existing:    existing,
		Missing:     missing,
	}, nil
}

// GetEpisodeSubtitles scans embedded + sidecar subtitles and computes missing languages for one episode.
func (s *Service) GetEpisodeSubtitles(ctx context.Context, episodeID int64) (MediaSubtitles, error) {
	ep, err := s.store.ReadQueries().GetEpisode(ctx, episodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return MediaSubtitles{}, ErrNotFound
	}
	if err != nil {
		return MediaSubtitles{}, fmt.Errorf("load episode %d: %w", episodeID, err)
	}
	// A subtitle replacement moves the old file aside before it publishes
	// the new one; the scan waits for it rather than see either half.
	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Series(ep.SeriesID))
	if err != nil {
		return MediaSubtitles{}, err
	}
	defer lock.Unlock()
	if ep, err = s.store.ReadQueries().GetEpisode(ctx, episodeID); errors.Is(err, sql.ErrNoRows) {
		return MediaSubtitles{}, ErrNotFound
	} else if err != nil {
		return MediaSubtitles{}, fmt.Errorf("load episode %d: %w", episodeID, err)
	}
	if err := s.settleBeforeScan(ctx, lock); err != nil {
		return MediaSubtitles{}, err
	}
	series, err := s.store.ReadQueries().GetSeries(ctx, ep.SeriesID)
	if err != nil {
		return MediaSubtitles{}, fmt.Errorf("load series %d: %w", ep.SeriesID, err)
	}
	cfg, err := s.GetSettings(ctx)
	if err != nil {
		return MediaSubtitles{}, err
	}

	var videoPath string
	var mediaInfo *domain.MediaInfo
	if ep.EpisodeFileID.Valid {
		if ef, err := s.store.ReadQueries().GetEpisodeFile(ctx, ep.EpisodeFileID.Int64); err == nil {
			videoPath = resolveMediaFilePath(series.Path, ef.Path, ef.RelativePath)
			mediaInfo = parseMediaInfoJSON(ef.MediaInfoJson)
		}
	}

	profile, hasProfile := s.resolveEffectiveProfile(ctx, series.SubtitleProfileID, cfg.DefaultSeriesProfileID)
	existing := ScanVideoSubtitles(videoPath, mediaInfo, cfg)
	missing := []LanguageItem{}
	if hasProfile && videoPath != "" {
		missing = ComputeMissingLanguages(profile, existing)
	}

	title := fmt.Sprintf("%s - S%02dE%02d - %s", series.Title, ep.SeasonNumber, ep.EpisodeNumber, ep.Title)
	return MediaSubtitles{
		MediaType:   domain.MediaTypeSeries,
		SeriesID:    series.ID,
		EpisodeID:   ep.ID,
		Title:       title,
		VideoPath:   videoPath,
		ProfileID:   profile.ID,
		ProfileName: profile.Name,
		Existing:    existing,
		Missing:     missing,
	}, nil
}

func normalizeWantedFilterKey(mediaTypeFilter string) string {
	switch strings.ToLower(strings.TrimSpace(mediaTypeFilter)) {
	case "movie", "movies":
		return "movie"
	case "series", "episode", "episodes":
		return "series"
	default:
		return "all"
	}
}

// ListWantedPage returns a paginated slice of wanted subtitles along with the total count,
// reusing a short-lived snapshot across consecutive page turns unless forceRefresh is true.
func (s *Service) ListWantedPage(ctx context.Context, mediaTypeFilter string, page, pageSize int, forceRefresh bool) ([]WantedItem, int, error) {
	page, pageSize = NormalizePageParams(page, pageSize)
	filterKey := normalizeWantedFilterKey(mediaTypeFilter)

	var all []WantedItem
	var epoch uint64
	hit := false
	s.mu.Lock()
	epoch = s.wantedEpoch
	if !forceRefresh {
		if entry, ok := s.wantedCache[filterKey]; ok && time.Since(entry.fetchedAt) < wantedCacheTTL {
			all = entry.items
			hit = true
		}
	}
	s.mu.Unlock()

	if !hit {
		scanned, err := s.ListWanted(ctx, filterKey)
		if err != nil {
			return nil, 0, err
		}
		all = scanned
		s.mu.Lock()
		if s.wantedEpoch == epoch {
			s.wantedCache[filterKey] = cachedWanted{
				items:     all,
				fetchedAt: time.Now(),
			}
		}
		s.mu.Unlock()
	}

	total := len(all)
	offset, ok := pageOffset(page, pageSize)
	if !ok || offset >= int64(total) {
		return []WantedItem{}, total, nil
	}
	start := int(offset)
	end := min(start+pageSize, total)
	out := make([]WantedItem, end-start)
	copy(out, all[start:end])
	return out, total, nil
}

// ListWanted returns all imported movies and episodes that are missing one or more profile languages.
func (s *Service) ListWanted(ctx context.Context, mediaTypeFilter string) ([]WantedItem, error) {
	cfg, err := s.GetSettings(ctx)
	if err != nil {
		return nil, err
	}
	profiles, err := s.ListProfiles(ctx)
	if err != nil {
		return nil, err
	}
	profileMap := make(map[int64]Profile, len(profiles))
	for _, p := range profiles {
		profileMap[p.ID] = p
	}

	filter := strings.ToLower(strings.TrimSpace(mediaTypeFilter))
	wanted := make([]WantedItem, 0, 16)

	if filter == "" || filter == "all" || filter == "movie" || filter == "movies" {
		movies, err := s.store.ReadQueries().ListMovies(ctx)
		if err != nil {
			return nil, fmt.Errorf("list movies for wanted subtitles: %w", err)
		}
		movieFiles, err := s.store.ReadQueries().ListMovieFiles(ctx)
		if err != nil {
			return nil, fmt.Errorf("list movie files for wanted subtitles: %w", err)
		}
		mfByMovie := make(map[int64]sqlc.MovieFile, len(movieFiles))
		for _, mf := range movieFiles {
			mfByMovie[mf.MovieID] = mf
		}
		for _, m := range movies {
			mf, hasFile := mfByMovie[m.ID]
			if !hasFile {
				continue
			}
			profID := cfg.DefaultMovieProfileID
			if m.SubtitleProfileID.Valid && m.SubtitleProfileID.Int64 > 0 {
				profID = m.SubtitleProfileID.Int64
			}
			prof, ok := profileMap[profID]
			if !ok || len(prof.Items) == 0 {
				continue
			}
			videoPath := resolveMediaFilePath(m.Path, mf.Path, mf.RelativePath)
			if videoPath == "" {
				continue
			}
			existing := ScanVideoSubtitles(videoPath, parseMediaInfoJSON(mf.MediaInfoJson), cfg)
			missing := ComputeMissingLanguages(prof, existing)
			if len(missing) == 0 {
				continue
			}
			wanted = append(wanted, WantedItem{
				MediaType:   domain.MediaTypeMovie,
				MovieID:     m.ID,
				Title:       m.Title,
				Year:        int(m.Year),
				VideoPath:   videoPath,
				ProfileID:   prof.ID,
				ProfileName: prof.Name,
				Missing:     missing,
			})
		}
	}

	if filter == "" || filter == "all" || filter == "series" || filter == "episode" || filter == "episodes" {
		allSeries, err := s.store.ReadQueries().ListSeries(ctx)
		if err != nil {
			return nil, fmt.Errorf("list series for wanted subtitles: %w", err)
		}
		epFiles, err := s.store.ReadQueries().ListEpisodeFiles(ctx)
		if err != nil {
			return nil, fmt.Errorf("list episode files for wanted subtitles: %w", err)
		}
		efByID := make(map[int64]sqlc.EpisodeFile, len(epFiles))
		for _, ef := range epFiles {
			efByID[ef.ID] = ef
		}
		for _, ser := range allSeries {
			profID := cfg.DefaultSeriesProfileID
			if ser.SubtitleProfileID.Valid && ser.SubtitleProfileID.Int64 > 0 {
				profID = ser.SubtitleProfileID.Int64
			}
			prof, ok := profileMap[profID]
			if !ok || len(prof.Items) == 0 {
				continue
			}
			eps, err := s.store.ReadQueries().ListEpisodesBySeries(ctx, ser.ID)
			if err != nil {
				return nil, fmt.Errorf("list episodes for series %d: %w", ser.ID, err)
			}
			for _, ep := range eps {
				if !ep.EpisodeFileID.Valid {
					continue
				}
				ef, hasFile := efByID[ep.EpisodeFileID.Int64]
				if !hasFile {
					continue
				}
				videoPath := resolveMediaFilePath(ser.Path, ef.Path, ef.RelativePath)
				if videoPath == "" {
					continue
				}
				existing := ScanVideoSubtitles(videoPath, parseMediaInfoJSON(ef.MediaInfoJson), cfg)
				missing := ComputeMissingLanguages(prof, existing)
				if len(missing) == 0 {
					continue
				}
				wanted = append(wanted, WantedItem{
					MediaType:     domain.MediaTypeSeries,
					SeriesID:      ser.ID,
					EpisodeID:     ep.ID,
					Title:         ep.Title,
					SeriesTitle:   ser.Title,
					SeasonNumber:  int(ep.SeasonNumber),
					EpisodeNumber: int(ep.EpisodeNumber),
					Year:          int(ser.Year),
					VideoPath:     videoPath,
					ProfileID:     prof.ID,
					ProfileName:   prof.Name,
					Missing:       missing,
				})
			}
		}
	}

	return wanted, nil
}

// SearchMovie queries enabled movie-capable providers for subtitle candidates for movieID.
func (s *Service) SearchMovie(ctx context.Context, movieID int64, langFilter string) ([]Candidate, error) {
	target, profile, _, err := s.buildMovieTarget(ctx, movieID)
	if err != nil {
		return nil, err
	}
	desired := desiredLanguagesForSearch(profile, langFilter)
	return s.searchTarget(ctx, target, profile, desired)
}

// SearchEpisode queries enabled series-capable providers for subtitle candidates for episodeID.
func (s *Service) SearchEpisode(ctx context.Context, episodeID int64, langFilter string) ([]Candidate, error) {
	target, profile, _, err := s.buildEpisodeTarget(ctx, episodeID)
	if err != nil {
		return nil, err
	}
	desired := desiredLanguagesForSearch(profile, langFilter)
	return s.searchTarget(ctx, target, profile, desired)
}

// DownloadForMovie downloads cand, post-processes it, writes the sidecar next to the movie file, and logs history.
func (s *Service) DownloadForMovie(ctx context.Context, movieID int64, cand Candidate) (DiskSubtitle, error) {
	target, profile, _, err := s.buildMovieTarget(ctx, movieID)
	if err != nil {
		return DiskSubtitle{}, err
	}
	return s.downloadForTarget(ctx, target, profile, cand, "downloaded")
}

// DownloadForEpisode downloads cand, post-processes it, writes the sidecar next to the episode file, and logs history.
func (s *Service) DownloadForEpisode(ctx context.Context, episodeID int64, cand Candidate) (DiskSubtitle, error) {
	target, profile, _, err := s.buildEpisodeTarget(ctx, episodeID)
	if err != nil {
		return DiskSubtitle{}, err
	}
	return s.downloadForTarget(ctx, target, profile, cand, "downloaded")
}

// AutoSearchMovie searches and downloads the best candidate meeting MinScoreMovie for each missing language.
func (s *Service) AutoSearchMovie(ctx context.Context, movieID int64) (AutoSearchResult, error) {
	target, profile, _, err := s.buildMovieTarget(ctx, movieID)
	if err != nil {
		return AutoSearchResult{}, err
	}
	return s.autoSearchTarget(ctx, target, profile)
}

// AutoSearchEpisode searches and downloads the best candidate meeting MinScoreEpisode for each missing language.
func (s *Service) AutoSearchEpisode(ctx context.Context, episodeID int64) (AutoSearchResult, error) {
	target, profile, _, err := s.buildEpisodeTarget(ctx, episodeID)
	if err != nil {
		return AutoSearchResult{}, err
	}
	return s.autoSearchTarget(ctx, target, profile)
}

// ScanWantedSummary summarizes a batch wanted subtitle scan.
type ScanWantedSummary struct {
	Scanned    int      `json:"scanned"`
	Downloaded int      `json:"downloaded"`
	Errors     []string `json:"errors,omitempty"`
}

// ScanWantedAndDownload scans wanted movies & episodes (up to maxWantedPerRun) and downloads best matches.
func (s *Service) ScanWantedAndDownload(ctx context.Context) (ScanWantedSummary, error) {
	wanted, err := s.ListWanted(ctx, "all")
	if err != nil {
		return ScanWantedSummary{}, err
	}

	var summary ScanWantedSummary
	limit := min(len(wanted), maxWantedPerRun)
	for i := range limit {
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		item := wanted[i]
		summary.Scanned++

		var res AutoSearchResult
		var runErr error
		if item.MediaType == domain.MediaTypeMovie {
			res, runErr = s.AutoSearchMovie(ctx, item.MovieID)
		} else {
			res, runErr = s.AutoSearchEpisode(ctx, item.EpisodeID)
		}
		summary.Downloaded += len(res.Downloaded)
		summary.Errors = append(summary.Errors, res.Errors...)
		if runErr != nil {
			summary.Errors = append(summary.Errors, fmt.Sprintf("%s: %v", item.Title, runErr))
			if errors.Is(runErr, ErrDownloadLimitReached) || errors.Is(runErr, ErrRateLimited) {
				break
			}
		}
	}
	return summary, nil
}

// DeleteMovieSubtitle safely removes an adjacent sidecar subtitle file and records history.
func (s *Service) DeleteMovieSubtitle(ctx context.Context, movieID int64, subPath string) error {
	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Movie(movieID))
	if err != nil {
		return err
	}
	defer lock.Unlock()
	// A movie deleted while this waited is not found, even while the
	// recovery of its files still fails.
	if _, err := s.store.ReadQueries().GetMovie(ctx, movieID); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("load movie %d: %w", movieID, err)
	}
	if err := s.settleBeforeDelete(ctx, lock); err != nil {
		return err
	}
	target, _, _, err := s.buildMovieTarget(ctx, movieID)
	if err != nil {
		return err
	}
	if err := checkSidecarDeletion(target.VideoPath, subPath); err != nil {
		return err
	}
	lang, forced, hi := parseSidecarSuffixFromPath(target.VideoPath, subPath)
	if err := s.removeSidecar(ctx, lock, subPath, func(q *sqlc.Queries) error {
		_, err := q.CreateSubtitleHistory(ctx, sqlc.CreateSubtitleHistoryParams{
			MediaType:    string(domain.MediaTypeMovie),
			MovieID:      sql.NullInt64{Int64: movieID, Valid: true},
			Action:       "deleted",
			Provider:     "manual",
			Language:     lang,
			Forced:       boolToInt(forced),
			Hi:           boolToInt(hi),
			SubtitlePath: subPath,
			Description:  fmt.Sprintf("Deleted %s subtitle for %s", LanguageDisplayName(lang), target.Title),
			CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		})
		return err
	}); err != nil {
		return err
	}
	s.InvalidateWantedCache()
	s.emit("subtitleDeleted", map[string]any{"mediaType": "movie", "movieId": movieID, "path": subPath})
	return nil
}

// DeleteEpisodeSubtitle safely removes an adjacent sidecar subtitle file and records history.
func (s *Service) DeleteEpisodeSubtitle(ctx context.Context, episodeID int64, subPath string) error {
	ep, err := s.store.ReadQueries().GetEpisode(ctx, episodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("load episode %d: %w", episodeID, err)
	}
	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Series(ep.SeriesID))
	if err != nil {
		return err
	}
	defer lock.Unlock()
	// An episode deleted, or moved to another series, while this waited
	// is not found under this lock, even while the recovery of its
	// series' files still fails.
	if now, err := s.store.ReadQueries().GetEpisode(ctx, episodeID); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("load episode %d: %w", episodeID, err)
	} else if now.SeriesID != ep.SeriesID {
		return fmt.Errorf("%w: episode %d moved to another series", ErrStaleMediaFile, episodeID)
	}
	if err := s.settleBeforeDelete(ctx, lock); err != nil {
		return err
	}
	// The episode's file may have changed while this waited for the lock:
	// only the target as it is now owns the subtitle.
	target, _, _, err := s.buildEpisodeTarget(ctx, episodeID)
	if err != nil {
		return err
	}
	if target.SeriesID != ep.SeriesID {
		return fmt.Errorf("%w: episode %d moved to another series", ErrStaleMediaFile, episodeID)
	}
	if err := checkSidecarDeletion(target.VideoPath, subPath); err != nil {
		return err
	}
	lang, forced, hi := parseSidecarSuffixFromPath(target.VideoPath, subPath)
	if err := s.removeSidecar(ctx, lock, subPath, func(q *sqlc.Queries) error {
		_, err := q.CreateSubtitleHistory(ctx, sqlc.CreateSubtitleHistoryParams{
			MediaType:    string(domain.MediaTypeSeries),
			SeriesID:     sql.NullInt64{Int64: target.SeriesID, Valid: true},
			EpisodeID:    sql.NullInt64{Int64: episodeID, Valid: true},
			Action:       "deleted",
			Provider:     "manual",
			Language:     lang,
			Forced:       boolToInt(forced),
			Hi:           boolToInt(hi),
			SubtitlePath: subPath,
			Description:  fmt.Sprintf("Deleted %s subtitle for %s S%02dE%02d", LanguageDisplayName(lang), target.SeriesTitle, target.SeasonNumber, target.EpisodeNumber),
			CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		})
		return err
	}); err != nil {
		return err
	}
	s.InvalidateWantedCache()
	s.emit("subtitleDeleted", map[string]any{"mediaType": "series", "episodeId": episodeID, "path": subPath})
	return nil
}

// BlocklistAdd adds a provider subtitle ID to the subtitle blocklist.
func (s *Service) BlocklistAdd(ctx context.Context, item BlocklistItem) (BlocklistItem, error) {
	if strings.TrimSpace(item.Provider) == "" || strings.TrimSpace(item.ProviderSubID) == "" {
		return BlocklistItem{}, fmt.Errorf("provider and providerSubId are required")
	}
	lang := item.Language
	if norm, ok := NormalizeLanguageCode(lang); ok {
		lang = norm
	}
	mediaType := item.MediaType
	if mediaType == "" {
		if item.EpisodeID != nil {
			mediaType = string(domain.MediaTypeSeries)
		} else {
			mediaType = string(domain.MediaTypeMovie)
		}
	}
	var movieID, episodeID sql.NullInt64
	if item.MovieID != nil && *item.MovieID > 0 {
		movieID = sql.NullInt64{Int64: *item.MovieID, Valid: true}
	}
	if item.EpisodeID != nil && *item.EpisodeID > 0 {
		episodeID = sql.NullInt64{Int64: *item.EpisodeID, Valid: true}
	}

	row, err := s.store.WriteQueries().CreateSubtitleBlocklist(ctx, sqlc.CreateSubtitleBlocklistParams{
		MediaType:     mediaType,
		MovieID:       movieID,
		EpisodeID:     episodeID,
		Provider:      strings.TrimSpace(item.Provider),
		ProviderSubID: strings.TrimSpace(item.ProviderSubID),
		Language:      lang,
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return BlocklistItem{}, fmt.Errorf("add subtitle blocklist: %w", err)
	}
	return decodeBlocklistRow(row), nil
}

// ListBlocklist returns all subtitle blocklist entries.
func (s *Service) ListBlocklist(ctx context.Context) ([]BlocklistItem, error) {
	rows, err := s.store.ReadQueries().ListSubtitleBlocklist(ctx)
	if err != nil {
		return nil, fmt.Errorf("list subtitle blocklist: %w", err)
	}
	out := make([]BlocklistItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, decodeBlocklistRow(r))
	}
	return out, nil
}

// ListBlocklistPage returns paginated subtitle blocklist entries and the total count
// from a single read-only SQLite snapshot so total and records stay consistent.
func (s *Service) ListBlocklistPage(ctx context.Context, page, pageSize int) ([]BlocklistItem, int64, error) {
	page, pageSize = NormalizePageParams(page, pageSize)
	tx, err := s.store.ReaderDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, fmt.Errorf("begin blocklist read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	q := sqlc.New(tx)
	total, err := q.CountSubtitleBlocklist(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count subtitle blocklist: %w", err)
	}
	offset, ok := pageOffset(page, pageSize)
	if !ok || offset >= total {
		return []BlocklistItem{}, total, nil
	}
	rows, err := q.ListSubtitleBlocklistPage(ctx, sqlc.ListSubtitleBlocklistPageParams{
		Limit:  int64(pageSize),
		Offset: offset,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list subtitle blocklist page: %w", err)
	}
	out := make([]BlocklistItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, decodeBlocklistRow(r))
	}
	return out, total, nil
}

// DeleteBlocklist removes one entry from the subtitle blocklist.
func (s *Service) DeleteBlocklist(ctx context.Context, id int64) error {
	return s.store.WriteQueries().DeleteSubtitleBlocklist(ctx, id)
}

// ListHistory returns paginated subtitle history rows and the total count
// from a single read-only SQLite snapshot so total and records stay consistent.
func (s *Service) ListHistory(ctx context.Context, page, pageSize int) ([]HistoryItem, int64, error) {
	page, pageSize = NormalizePageParams(page, pageSize)
	tx, err := s.store.ReaderDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, fmt.Errorf("begin history read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	q := sqlc.New(tx)
	total, err := q.CountSubtitleHistory(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count subtitle history: %w", err)
	}
	offset, ok := pageOffset(page, pageSize)
	if !ok || offset >= total {
		return []HistoryItem{}, total, nil
	}
	rows, err := q.ListSubtitleHistory(ctx, sqlc.ListSubtitleHistoryParams{
		Limit:  int64(pageSize),
		Offset: offset,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list subtitle history: %w", err)
	}
	out := make([]HistoryItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, decodeHistoryRow(r))
	}
	return out, total, nil
}

// --- Internal helpers ---

func (s *Service) searchTarget(ctx context.Context, target SearchTarget, profile Profile, desired []LanguageItem) ([]Candidate, error) {
	if len(desired) == 0 {
		return []Candidate{}, nil
	}

	activeProviders, priorityByKind, needsHash, err := s.loadActiveProviders(ctx, target.MediaType)
	if err != nil {
		return nil, err
	}
	if len(activeProviders) == 0 {
		return []Candidate{}, nil
	}

	if needsHash && target.FileHash == "" && target.VideoPath != "" {
		if hash, size, err := ComputeOpenSubtitlesHash(target.VideoPath); err == nil && hash != "" {
			target.FileHash = hash
			if target.FileSize == 0 {
				target.FileSize = size
			}
		}
	}

	type provResult struct {
		cands []Candidate
		err   error
	}
	results := make([]provResult, len(activeProviders))
	var wg sync.WaitGroup
	for i, prov := range activeProviders {
		wg.Add(1)
		go func(idx int, p Provider) {
			defer wg.Done()
			pCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
			defer cancel()
			cands, searchErr := p.Search(pCtx, target, desired)
			results[idx] = provResult{cands: cands, err: searchErr}
		}(i, prov)
	}
	wg.Wait()

	var all []Candidate
	var errs []error
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, r.err)
			s.logger.Warn("subtitle provider search error", "error", r.err)
			continue
		}
		all = append(all, r.cands...)
	}
	if len(all) == 0 && len(errs) == len(activeProviders) && len(errs) > 0 {
		return nil, errs[0]
	}

	filtered := make([]Candidate, 0, len(all))
	for _, cand := range all {
		if !MatchesProfileFilters(profile, cand) {
			continue
		}
		if s.isBlocklisted(ctx, target, cand.Provider, cand.ID) {
			continue
		}
		bestDesired := matchDesiredLanguage(desired, cand)
		if bestDesired == nil {
			continue
		}
		ScoreCandidate(target, *bestDesired, &cand)
		filtered = append(filtered, cand)
	}

	slices.SortFunc(filtered, func(a, b Candidate) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if a.HashMatched != b.HashMatched {
			if a.HashMatched {
				return -1
			}
			return 1
		}
		pa := priorityByKind[ProviderKind(a.Provider)]
		pb := priorityByKind[ProviderKind(b.Provider)]
		if c := cmp.Compare(pa, pb); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return filtered, nil
}

func shouldOmitSingleLanguageSuffix(cfg Settings, profile Profile, candLang string) bool {
	if !cfg.SingleLanguageNoSuffix || len(profile.Items) != 1 {
		return false
	}
	candCode, okCand := NormalizeLanguageCode(candLang)
	itemCode, okItem := NormalizeLanguageCode(profile.Items[0].Code2)
	return okCand && okItem && candCode == itemCode
}

func (s *Service) downloadForTarget(ctx context.Context, target SearchTarget, profile Profile, cand Candidate, action string) (DiskSubtitle, error) {
	if strings.TrimSpace(target.VideoPath) == "" {
		return DiskSubtitle{}, ErrNoMediaFile
	}
	kind := ProviderKind(strings.TrimSpace(cand.Provider))
	if !kind.Valid() {
		return DiskSubtitle{}, fmt.Errorf("%w: unsupported provider %q", ErrNotFound, cand.Provider)
	}

	prov, err := s.getProviderInstance(ctx, kind)
	if err != nil {
		return DiskSubtitle{}, err
	}

	cfg, err := s.GetSettings(ctx)
	if err != nil {
		return DiskSubtitle{}, err
	}

	singleNoSuffix := shouldOmitSingleLanguageSuffix(cfg, profile, cand.Language)
	destPath, err := BuildSidecarPath(target.VideoPath, cand.Language, cand.Forced, cand.HI, singleNoSuffix)
	if err != nil {
		return DiskSubtitle{}, err
	}
	if err := validateSidecarOwnership(target.VideoPath, destPath); err != nil {
		return DiskSubtitle{}, err
	}
	if err := ensureRegularOrMissingDestination(destPath); err != nil {
		return DiskSubtitle{}, err
	}

	isMovie := target.MediaType == domain.MediaTypeMovie && target.MovieID > 0
	// The size seen before the provider download; -1 when the file is absent
	// because a move or rename has staged it away. The authoritative check
	// runs under the media's lock, after any move finishes.
	videoSize := int64(-1)
	info, err := os.Stat(target.VideoPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		info = nil
	case err != nil:
		return DiskSubtitle{}, fmt.Errorf("stat video: %w", err)
	case !info.Mode().IsRegular():
		return DiskSubtitle{}, ErrNoMediaFile
	default:
		videoSize = info.Size()
	}
	// An episode's video as it was before the provider download: the file
	// the subtitle is for. One a rename cut short has moved is settled
	// first, so the baseline is always a file on disk, never the catalog.
	var episodeVideo os.FileInfo
	if !isMovie {
		if episodeVideo = info; episodeVideo == nil {
			if episodeVideo, err = s.settledEpisodeVideo(ctx, target); err != nil {
				return DiskSubtitle{}, err
			}
		}
	}

	dlCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := prov.Download(dlCtx, cand)
	if err != nil {
		return DiskSubtitle{}, err
	}
	if len(raw) == 0 {
		return DiskSubtitle{}, fmt.Errorf("provider %s returned empty subtitle payload", kind)
	}

	processed := PostProcess(raw, cfg)
	code2, _ := NormalizeLanguageCode(cand.Language)
	// The history row is the catalog change of a download; it commits with
	// the subtitle, naming the target and destination the write settled on.
	record := func(q *sqlc.Queries) error {
		var movieID, seriesID, episodeID sql.NullInt64
		var desc string
		if target.MediaType == domain.MediaTypeMovie {
			movieID = sql.NullInt64{Int64: target.MovieID, Valid: true}
			desc = fmt.Sprintf("Downloaded %s subtitle for %s from %s", LanguageDisplayName(code2), target.Title, kind)
		} else {
			seriesID = sql.NullInt64{Int64: target.SeriesID, Valid: true}
			episodeID = sql.NullInt64{Int64: target.EpisodeID, Valid: true}
			desc = fmt.Sprintf("Downloaded %s subtitle for %s S%02dE%02d from %s", LanguageDisplayName(code2), target.SeriesTitle, target.SeasonNumber, target.EpisodeNumber, kind)
		}
		_, err := q.CreateSubtitleHistory(ctx, sqlc.CreateSubtitleHistoryParams{
			MediaType:    string(target.MediaType),
			MovieID:      movieID,
			SeriesID:     seriesID,
			EpisodeID:    episodeID,
			Action:       action,
			Provider:     string(kind),
			Language:     code2,
			Forced:       boolToInt(cand.Forced),
			Hi:           boolToInt(cand.HI),
			Score:        float64(cand.Score),
			SubtitlePath: destPath,
			Description:  desc,
			CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		})
		return err
	}
	if isMovie {
		writeErr := func() error {
			lock, lerr := fsjournal.LockMedia(ctx, s.store, fsjournal.Movie(target.MovieID))
			if lerr != nil {
				return lerr
			}
			defer lock.Unlock()
			if serr := s.settleMedia(ctx, lock); serr != nil {
				return serr
			}

			latestTarget, latestProfile, latestSettings, berr := s.buildMovieTarget(ctx, target.MovieID)
			if berr != nil {
				return berr
			}
			info, err := os.Stat(latestTarget.VideoPath)
			if errors.Is(err, os.ErrNotExist) {
				return ErrNoMediaFile
			}
			if err != nil {
				return fmt.Errorf("stat refreshed video: %w", err)
			}
			if !info.Mode().IsRegular() {
				return ErrNoMediaFile
			}
			wantSize := videoSize
			if wantSize < 0 {
				wantSize = target.FileSize
			}
			if info.Size() != wantSize || (target.MovieFileID > 0 && (latestTarget.MovieFileID != target.MovieFileID || latestTarget.FileSize != target.FileSize)) {
				return fmt.Errorf("%w: movie file changed during download", ErrStaleMediaFile)
			}
			target = latestTarget
			singleNoSuffix = shouldOmitSingleLanguageSuffix(latestSettings, latestProfile, cand.Language)
			latestDest, perr := BuildSidecarPath(target.VideoPath, cand.Language, cand.Forced, cand.HI, singleNoSuffix)
			if perr != nil {
				return perr
			}
			if oerr := validateSidecarOwnership(target.VideoPath, latestDest); oerr != nil {
				return oerr
			}
			destPath = latestDest
			return s.writeSidecar(ctx, lock, destPath, processed, record)
		}()
		if writeErr != nil {
			return DiskSubtitle{}, writeErr
		}
	} else {
		// As for a movie: under the series lock, the episode is read
		// again, so a rename that moved its video while the provider was
		// downloading is followed, and the subtitle is named after the
		// video as it is now. A replacement of the episode's file is
		// refused.
		writeErr := func() error {
			lock, lerr := fsjournal.LockMedia(ctx, s.store, fsjournal.Series(target.SeriesID))
			if lerr != nil {
				return lerr
			}
			defer lock.Unlock()
			// A rename cut short is finished, or rolled back, first: the
			// episode's path is read as it will stay.
			if serr := s.settleMedia(ctx, lock); serr != nil {
				return serr
			}
			latestTarget, latestProfile, latestSettings, berr := s.buildEpisodeTarget(ctx, target.EpisodeID)
			if berr != nil {
				return berr
			}
			info, err := os.Stat(latestTarget.VideoPath)
			if errors.Is(err, os.ErrNotExist) {
				return ErrNoMediaFile
			}
			if err != nil {
				return fmt.Errorf("stat refreshed video: %w", err)
			}
			if !info.Mode().IsRegular() {
				return ErrNoMediaFile
			}
			// The video on disk too: one replaced, in place or by another
			// file renamed over it, with no rescan to tell the catalog, is
			// another release. A journaled rename keeps the file itself.
			if !sameVideo(info, episodeVideo) || latestTarget.SeriesID != target.SeriesID || latestTarget.FileSize != target.FileSize || (target.EpisodeFileID > 0 && latestTarget.EpisodeFileID != target.EpisodeFileID) {
				return fmt.Errorf("%w: episode file changed during download", ErrStaleMediaFile)
			}
			target = latestTarget
			singleNoSuffix = shouldOmitSingleLanguageSuffix(latestSettings, latestProfile, cand.Language)
			latestDest, perr := BuildSidecarPath(target.VideoPath, cand.Language, cand.Forced, cand.HI, singleNoSuffix)
			if perr != nil {
				return perr
			}
			if oerr := validateSidecarOwnership(target.VideoPath, latestDest); oerr != nil {
				return oerr
			}
			if derr := ensureRegularOrMissingDestination(latestDest); derr != nil {
				return derr
			}
			destPath = latestDest
			return s.writeSidecar(ctx, lock, destPath, processed, record)
		}()
		if writeErr != nil {
			return DiskSubtitle{}, writeErr
		}
	}

	sub := DiskSubtitle{
		Language:     code2,
		LanguageName: LanguageDisplayName(code2),
		Forced:       cand.Forced,
		HI:           cand.HI,
		Format:       "srt",
		Path:         destPath,
		Embedded:     false,
	}
	s.InvalidateWantedCache()
	s.emit("subtitleDownloaded", map[string]any{
		"mediaType": string(target.MediaType),
		"movieId":   target.MovieID,
		"seriesId":  target.SeriesID,
		"episodeId": target.EpisodeID,
		"language":  code2,
		"provider":  string(kind),
		"path":      destPath,
	})
	return sub, nil
}

func (s *Service) autoSearchTarget(ctx context.Context, target SearchTarget, profile Profile) (AutoSearchResult, error) {
	cfg, err := s.GetSettings(ctx)
	if err != nil {
		return AutoSearchResult{}, err
	}
	var mediaInfo *domain.MediaInfo
	if target.MediaType == domain.MediaTypeMovie {
		if mf, err := s.store.ReadQueries().GetMovieFileByMovieID(ctx, target.MovieID); err == nil {
			mediaInfo = parseMediaInfoJSON(mf.MediaInfoJson)
		}
	} else if ep, err := s.store.ReadQueries().GetEpisode(ctx, target.EpisodeID); err == nil && ep.EpisodeFileID.Valid {
		if ef, err := s.store.ReadQueries().GetEpisodeFile(ctx, ep.EpisodeFileID.Int64); err == nil {
			mediaInfo = parseMediaInfoJSON(ef.MediaInfoJson)
		}
	}

	existing := ScanVideoSubtitles(target.VideoPath, mediaInfo, cfg)
	missing := ComputeMissingLanguages(profile, existing)
	if len(missing) == 0 {
		return AutoSearchResult{Downloaded: []DiskSubtitle{}, Missing: []LanguageItem{}}, nil
	}

	minScore := cfg.MinScoreMovie
	if target.MediaType == domain.MediaTypeSeries {
		minScore = cfg.MinScoreEpisode
	}

	cands, err := s.searchTarget(ctx, target, profile, missing)
	if err != nil {
		return AutoSearchResult{Downloaded: []DiskSubtitle{}, Missing: missing}, err
	}

	res := AutoSearchResult{Downloaded: []DiskSubtitle{}}
	for _, want := range missing {
		var best *Candidate
		for i := range cands {
			c := &cands[i]
			if c.Language != want.Code2 || c.Forced != want.Forced {
				continue
			}
			if want.HI && !c.HI {
				continue
			}
			if !want.HI && !want.Forced && c.HI {
				continue
			}
			if c.Score < minScore {
				continue
			}
			best = c
			break
		}
		if best == nil {
			continue
		}
		dl, dlErr := s.downloadForTarget(ctx, target, profile, *best, "downloaded")
		if dlErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s (%s): %v", want.Name, best.Provider, dlErr))
			if errors.Is(dlErr, ErrDownloadLimitReached) || errors.Is(dlErr, ErrRateLimited) {
				existing = ScanVideoSubtitles(target.VideoPath, mediaInfo, cfg)
				res.Missing = ComputeMissingLanguages(profile, existing)
				return res, dlErr
			}
			continue
		}
		res.Downloaded = append(res.Downloaded, dl)
		existing = append(existing, dl)
	}

	res.Missing = ComputeMissingLanguages(profile, existing)
	return res, nil
}

func (s *Service) buildMovieTarget(ctx context.Context, movieID int64) (SearchTarget, Profile, Settings, error) {
	movie, err := s.store.ReadQueries().GetMovie(ctx, movieID)
	if errors.Is(err, sql.ErrNoRows) {
		return SearchTarget{}, Profile{}, Settings{}, ErrNotFound
	}
	if err != nil {
		return SearchTarget{}, Profile{}, Settings{}, fmt.Errorf("load movie %d: %w", movieID, err)
	}
	mf, err := s.store.ReadQueries().GetMovieFileByMovieID(ctx, movieID)
	if errors.Is(err, sql.ErrNoRows) {
		return SearchTarget{}, Profile{}, Settings{}, ErrNoMediaFile
	}
	if err != nil {
		return SearchTarget{}, Profile{}, Settings{}, fmt.Errorf("load movie file for %d: %w", movieID, err)
	}
	cfg, err := s.GetSettings(ctx)
	if err != nil {
		return SearchTarget{}, Profile{}, Settings{}, err
	}
	profile, _ := s.resolveEffectiveProfile(ctx, movie.SubtitleProfileID, cfg.DefaultMovieProfileID)

	videoPath := resolveMediaFilePath(movie.Path, mf.Path, mf.RelativePath)
	if videoPath == "" {
		return SearchTarget{}, Profile{}, Settings{}, ErrNoMediaFile
	}
	qm := parseQualityJSON(mf.QualityJson)
	mi := parseMediaInfoJSON(mf.MediaInfoJson)

	target := SearchTarget{
		MediaType:    domain.MediaTypeMovie,
		MovieID:      movie.ID,
		MovieFileID:  mf.ID,
		Title:        movie.Title,
		Year:         int(movie.Year),
		IMDbID:       movie.ImdbID,
		TMDBID:       int(movie.TmdbID),
		VideoPath:    videoPath,
		SceneName:    firstNonEmpty(mf.SceneName, filepath.Base(videoPath)),
		ReleaseGroup: mf.ReleaseGroup,
		Source:       string(qm.Quality.Source),
		FileSize:     mf.Size,
	}
	if qm.Quality.Resolution > 0 {
		target.Resolution = strconv.Itoa(qm.Quality.Resolution) + "p"
	}
	if mi != nil {
		target.VideoCodec = mi.VideoFormat
		target.AudioCodec = mi.AudioCodec
		if target.Resolution == "" {
			target.Resolution = mi.Resolution
		}
	}
	return target, profile, cfg, nil
}

func (s *Service) buildEpisodeTarget(ctx context.Context, episodeID int64) (SearchTarget, Profile, Settings, error) {
	ep, err := s.store.ReadQueries().GetEpisode(ctx, episodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return SearchTarget{}, Profile{}, Settings{}, ErrNotFound
	}
	if err != nil {
		return SearchTarget{}, Profile{}, Settings{}, fmt.Errorf("load episode %d: %w", episodeID, err)
	}
	if !ep.EpisodeFileID.Valid {
		return SearchTarget{}, Profile{}, Settings{}, ErrNoMediaFile
	}
	series, err := s.store.ReadQueries().GetSeries(ctx, ep.SeriesID)
	if err != nil {
		return SearchTarget{}, Profile{}, Settings{}, fmt.Errorf("load series %d: %w", ep.SeriesID, err)
	}
	ef, err := s.store.ReadQueries().GetEpisodeFile(ctx, ep.EpisodeFileID.Int64)
	if errors.Is(err, sql.ErrNoRows) {
		return SearchTarget{}, Profile{}, Settings{}, ErrNoMediaFile
	}
	if err != nil {
		return SearchTarget{}, Profile{}, Settings{}, fmt.Errorf("load episode file %d: %w", ep.EpisodeFileID.Int64, err)
	}
	cfg, err := s.GetSettings(ctx)
	if err != nil {
		return SearchTarget{}, Profile{}, Settings{}, err
	}
	profile, _ := s.resolveEffectiveProfile(ctx, series.SubtitleProfileID, cfg.DefaultSeriesProfileID)

	videoPath := resolveMediaFilePath(series.Path, ef.Path, ef.RelativePath)
	if videoPath == "" {
		return SearchTarget{}, Profile{}, Settings{}, ErrNoMediaFile
	}
	qm := parseQualityJSON(ef.QualityJson)
	mi := parseMediaInfoJSON(ef.MediaInfoJson)

	target := SearchTarget{
		MediaType:     domain.MediaTypeSeries,
		SeriesID:      series.ID,
		EpisodeID:     ep.ID,
		EpisodeFileID: ef.ID,
		Title:         ep.Title,
		SeriesTitle:   series.Title,
		Year:          int(series.Year),
		SeasonNumber:  int(ep.SeasonNumber),
		EpisodeNumber: int(ep.EpisodeNumber),
		IMDbID:        series.ImdbID,
		TMDBID:        int(series.TmdbID),
		TVDBID:        int(series.TvdbID),
		VideoPath:     videoPath,
		SceneName:     firstNonEmpty(ef.SceneName, filepath.Base(videoPath)),
		ReleaseGroup:  ef.ReleaseGroup,
		Source:        string(qm.Quality.Source),
		FileSize:      ef.Size,
	}
	if qm.Quality.Resolution > 0 {
		target.Resolution = strconv.Itoa(qm.Quality.Resolution) + "p"
	}
	if mi != nil {
		target.VideoCodec = mi.VideoFormat
		target.AudioCodec = mi.AudioCodec
		if target.Resolution == "" {
			target.Resolution = mi.Resolution
		}
	}
	return target, profile, cfg, nil
}

func (s *Service) resolveEffectiveProfile(ctx context.Context, explicit sql.NullInt64, defaultID int64) (Profile, bool) {
	id := defaultID
	if explicit.Valid && explicit.Int64 > 0 {
		id = explicit.Int64
	}
	if id <= 0 {
		return Profile{}, false
	}
	prof, err := s.GetProfile(ctx, id)
	if err != nil {
		return Profile{}, false
	}
	return prof, true
}

func (s *Service) loadActiveProviders(ctx context.Context, mediaType domain.MediaType) ([]Provider, map[ProviderKind]int, bool, error) {
	rows, err := s.store.ReadQueries().ListSubtitleProviders(ctx)
	if err != nil {
		return nil, nil, false, fmt.Errorf("list subtitle providers: %w", err)
	}
	var out []Provider
	priorities := make(map[ProviderKind]int, len(rows))
	needsHash := false
	for _, r := range rows {
		if r.Enabled == 0 {
			continue
		}
		kind := ProviderKind(r.Kind)
		if !kind.Valid() {
			continue
		}
		prov, err := s.getOrBuildProvider(kind, json.RawMessage(r.SettingsJson))
		if err != nil {
			s.logger.Warn("skip invalid subtitle provider", "kind", kind, "error", err)
			continue
		}
		if mediaType == domain.MediaTypeMovie && !prov.SupportsMovies() {
			continue
		}
		if mediaType == domain.MediaTypeSeries && !prov.SupportsSeries() {
			continue
		}
		if kind == ProviderKindOpenSubtitles {
			var osCfg OpenSubtitlesSettings
			if json.Unmarshal([]byte(r.SettingsJson), &osCfg) == nil && osCfg.UseHash {
				needsHash = true
			}
		}
		out = append(out, prov)
		priorities[kind] = int(r.Priority)
	}
	return out, priorities, needsHash, nil
}

func (s *Service) getProviderInstance(ctx context.Context, kind ProviderKind) (Provider, error) {
	row, err := s.store.ReadQueries().GetSubtitleProviderByKind(ctx, string(kind))
	if errors.Is(err, sql.ErrNoRows) {
		return s.getOrBuildProvider(kind, json.RawMessage(`{}`))
	}
	if err != nil {
		return nil, fmt.Errorf("load subtitle provider %s: %w", kind, err)
	}
	return s.getOrBuildProvider(kind, json.RawMessage(row.SettingsJson))
}

func (s *Service) getOrBuildProvider(kind ProviderKind, raw json.RawMessage) (Provider, error) {
	fingerprint := strings.TrimSpace(string(raw))
	s.mu.Lock()
	epoch := s.cacheEpoch
	if existing, ok := s.providers[kind]; ok && existing.settingsJSON == fingerprint {
		s.mu.Unlock()
		return existing.provider, nil
	}
	s.mu.Unlock()

	prov, err := s.buildProvider(kind, raw)
	if err != nil {
		return nil, err
	}

	// Replace any stale cached entry only if no invalidation occurred while building.
	s.mu.Lock()
	if s.cacheEpoch == epoch {
		s.providers[kind] = cachedProvider{settingsJSON: fingerprint, provider: prov}
	}
	s.mu.Unlock()
	return prov, nil
}

func (s *Service) buildProvider(kind ProviderKind, raw json.RawMessage) (Provider, error) {
	switch kind {
	case ProviderKindOpenSubtitles:
		var cfg OpenSubtitlesSettings
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return nil, fmt.Errorf("decode opensubtitles settings: %w", err)
			}
		}
		return NewOpenSubtitlesProvider(cfg, s.httpClient), nil
	case ProviderKindGestdown:
		var cfg GestdownSettings
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return nil, fmt.Errorf("decode gestdown settings: %w", err)
			}
		}
		return NewGestdownProvider(cfg, s.httpClient), nil
	case ProviderKindTVSubtitles:
		var cfg TVSubtitlesSettings
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return nil, fmt.Errorf("decode tvsubtitles settings: %w", err)
			}
		}
		return NewTVSubtitlesProvider(cfg, s.httpClient), nil
	default:
		return nil, fmt.Errorf("%w: unsupported provider %q", ErrNotFound, kind)
	}
}

func (s *Service) mergeProviderSettings(ctx context.Context, kind ProviderKind, incoming json.RawMessage) (json.RawMessage, error) {
	var existingRaw string
	if row, err := s.store.ReadQueries().GetSubtitleProviderByKind(ctx, string(kind)); err == nil {
		existingRaw = row.SettingsJson
	}
	if len(incoming) == 0 || string(incoming) == "null" {
		if existingRaw != "" {
			return json.RawMessage(existingRaw), nil
		}
		return json.RawMessage(`{}`), nil
	}

	switch kind {
	case ProviderKindOpenSubtitles:
		var prev, next OpenSubtitlesSettings
		if existingRaw != "" {
			_ = json.Unmarshal([]byte(existingRaw), &prev)
		}
		if err := json.Unmarshal(incoming, &next); err != nil {
			return nil, fmt.Errorf("invalid opensubtitles settings: %w", err)
		}
		if next.APIKey == secretMask {
			next.APIKey = prev.APIKey
		}
		if next.Password == secretMask {
			next.Password = prev.Password
		}
		out, err := json.Marshal(next)
		return out, err
	case ProviderKindGestdown:
		var next GestdownSettings
		if err := json.Unmarshal(incoming, &next); err != nil {
			return nil, fmt.Errorf("invalid gestdown settings: %w", err)
		}
		out, err := json.Marshal(next)
		return out, err
	case ProviderKindTVSubtitles:
		var next TVSubtitlesSettings
		if err := json.Unmarshal(incoming, &next); err != nil {
			return nil, fmt.Errorf("invalid tvsubtitles settings: %w", err)
		}
		out, err := json.Marshal(next)
		return out, err
	default:
		return json.RawMessage(`{}`), nil
	}
}

func (s *Service) isBlocklisted(ctx context.Context, target SearchTarget, provider, subID string) bool {
	if target.MediaType == domain.MediaTypeMovie {
		cnt, err := s.store.ReadQueries().IsSubtitleBlocklistedForMovie(ctx, sqlc.IsSubtitleBlocklistedForMovieParams{
			MovieID:       sql.NullInt64{Int64: target.MovieID, Valid: true},
			Provider:      provider,
			ProviderSubID: subID,
		})
		return err == nil && cnt > 0
	}
	cnt, err := s.store.ReadQueries().IsSubtitleBlocklistedForEpisode(ctx, sqlc.IsSubtitleBlocklistedForEpisodeParams{
		EpisodeID:     sql.NullInt64{Int64: target.EpisodeID, Valid: true},
		Provider:      provider,
		ProviderSubID: subID,
	})
	return err == nil && cnt > 0
}

func (s *Service) emit(eventType string, payload any) {
	if s.publish != nil {
		s.publish(eventType, payload)
	}
}

func desiredLanguagesForSearch(profile Profile, langFilter string) []LanguageItem {
	if trimmed := strings.TrimSpace(langFilter); trimmed != "" {
		if code2, ok := NormalizeLanguageCode(trimmed); ok {
			return []LanguageItem{{Code2: code2, Name: LanguageDisplayName(code2)}}
		}
	}
	if len(profile.Items) > 0 {
		return profile.Items
	}
	return []LanguageItem{{Code2: "en", Name: "English"}}
}

func matchDesiredLanguage(desired []LanguageItem, cand Candidate) *LanguageItem {
	var fallback *LanguageItem
	for i := range desired {
		d := &desired[i]
		if d.Code2 != cand.Language {
			continue
		}
		if d.Forced == cand.Forced && d.HI == cand.HI {
			return d
		}
		if fallback == nil {
			fallback = d
		}
	}
	return fallback
}

// NormalizeProfile validates and normalizes a subtitle profile using the same
// deduplication and trimming rules applied when saving profiles.
func NormalizeProfile(in Profile) (Profile, error) {
	return normalizeProfileInput(in)
}

func normalizeProfileInput(in Profile) (Profile, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return Profile{}, fmt.Errorf("profile name is required")
	}
	items := make([]LanguageItem, 0, len(in.Items))
	seen := make(map[string]struct{})
	for _, it := range in.Items {
		code2, ok := NormalizeLanguageCode(it.Code2)
		if !ok {
			return Profile{}, fmt.Errorf("unsupported language code %q", it.Code2)
		}
		key := fmt.Sprintf("%s:%v:%v", code2, it.Forced, it.HI)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		items = append(items, LanguageItem{
			Code2:  code2,
			Name:   LanguageDisplayName(code2),
			Forced: it.Forced,
			HI:     it.HI,
		})
	}
	if len(items) == 0 {
		return Profile{}, fmt.Errorf("profile must include at least one language")
	}

	cutoff := ""
	if strings.TrimSpace(in.CutoffCode2) != "" {
		if norm, ok := NormalizeLanguageCode(in.CutoffCode2); ok {
			cutoff = norm
		}
	}
	must := cleanStringSlice(in.MustContain)
	forbid := cleanStringSlice(in.MustNotContain)
	return Profile{
		ID:             in.ID,
		Name:           name,
		Items:          items,
		CutoffCode2:    cutoff,
		MustContain:    must,
		MustNotContain: forbid,
	}, nil
}

func cleanStringSlice(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if t := strings.TrimSpace(v); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func encodeProfileJSON(p Profile) (itemsJSON, mustJSON, forbidJSON string) {
	b1, _ := json.Marshal(p.Items)
	b2, _ := json.Marshal(p.MustContain)
	b3, _ := json.Marshal(p.MustNotContain)
	return string(b1), string(b2), string(b3)
}

func decodeProfileRow(r sqlc.SubtitleProfile) Profile {
	p := Profile{
		ID:             r.ID,
		Name:           r.Name,
		CutoffCode2:    r.CutoffCode2,
		Items:          []LanguageItem{},
		MustContain:    []string{},
		MustNotContain: []string{},
	}
	_ = json.Unmarshal([]byte(r.ItemsJson), &p.Items)
	for i := range p.Items {
		if p.Items[i].Name == "" {
			p.Items[i].Name = LanguageDisplayName(p.Items[i].Code2)
		}
	}
	_ = json.Unmarshal([]byte(r.MustContainJson), &p.MustContain)
	_ = json.Unmarshal([]byte(r.MustNotContainJson), &p.MustNotContain)
	return p
}

func decodeProviderRow(r sqlc.SubtitleProvider) ProviderConfig {
	kind := ProviderKind(r.Kind)
	name, desc, movies, series := providerMetadata(kind)
	if strings.TrimSpace(r.Name) != "" {
		name = r.Name
	}
	raw := json.RawMessage(r.SettingsJson)
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	return ProviderConfig{
		ID:             r.ID,
		Kind:           kind,
		Name:           name,
		Description:    desc,
		SupportsMovies: movies,
		SupportsSeries: series,
		Enabled:        r.Enabled != 0,
		Priority:       int(r.Priority),
		Settings:       raw,
	}
}

func maskProviderConfig(cfg ProviderConfig) ProviderConfig {
	if cfg.Kind != ProviderKindOpenSubtitles {
		return cfg
	}
	var osCfg OpenSubtitlesSettings
	if err := json.Unmarshal(cfg.Settings, &osCfg); err != nil {
		return cfg
	}
	if strings.TrimSpace(osCfg.APIKey) != "" {
		osCfg.APIKey = secretMask
	}
	if strings.TrimSpace(osCfg.Password) != "" {
		osCfg.Password = secretMask
	}
	if masked, err := json.Marshal(osCfg); err == nil {
		cfg.Settings = masked
	}
	return cfg
}

func decodeHistoryRow(r sqlc.SubtitleHistory) HistoryItem {
	t, _ := time.Parse(time.RFC3339, r.CreatedAt)
	item := HistoryItem{
		ID:           r.ID,
		MediaType:    r.MediaType,
		Action:       r.Action,
		Provider:     r.Provider,
		Language:     r.Language,
		LanguageName: LanguageDisplayName(r.Language),
		Forced:       r.Forced != 0,
		HI:           r.Hi != 0,
		Score:        r.Score,
		SubtitlePath: r.SubtitlePath,
		Description:  r.Description,
		CreatedAt:    t,
	}
	if r.MovieID.Valid {
		v := r.MovieID.Int64
		item.MovieID = &v
	}
	if r.SeriesID.Valid {
		v := r.SeriesID.Int64
		item.SeriesID = &v
	}
	if r.EpisodeID.Valid {
		v := r.EpisodeID.Int64
		item.EpisodeID = &v
	}
	return item
}

func decodeBlocklistRow(r sqlc.SubtitleBlocklist) BlocklistItem {
	t, _ := time.Parse(time.RFC3339, r.CreatedAt)
	item := BlocklistItem{
		ID:            r.ID,
		MediaType:     r.MediaType,
		Provider:      r.Provider,
		ProviderSubID: r.ProviderSubID,
		Language:      r.Language,
		LanguageName:  LanguageDisplayName(r.Language),
		CreatedAt:     t,
	}
	if r.MovieID.Valid {
		v := r.MovieID.Int64
		item.MovieID = &v
	}
	if r.EpisodeID.Valid {
		v := r.EpisodeID.Int64
		item.EpisodeID = &v
	}
	return item
}

func resolveMediaFilePath(parentDir, fullPath, relativePath string) string {
	if strings.TrimSpace(fullPath) != "" {
		if _, err := os.Stat(fullPath); err == nil {
			return fullPath
		}
	}
	if strings.TrimSpace(parentDir) != "" && strings.TrimSpace(relativePath) != "" {
		joined := filepath.Join(parentDir, relativePath)
		if _, err := os.Stat(joined); err == nil {
			return joined
		}
		if strings.TrimSpace(fullPath) == "" {
			return joined
		}
	}
	return strings.TrimSpace(fullPath)
}

func parseMediaInfoJSON(raw sql.NullString) *domain.MediaInfo {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	var mi domain.MediaInfo
	if err := json.Unmarshal([]byte(raw.String), &mi); err != nil {
		return nil
	}
	return &mi
}

func parseQualityJSON(raw string) domain.QualityModel {
	var qm domain.QualityModel
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &qm)
	}
	return qm
}

func parseSidecarSuffixFromPath(videoPath, subPath string) (string, bool, bool) {
	vStem := strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath))
	sNoExt := strings.TrimSuffix(filepath.Base(subPath), filepath.Ext(subPath))
	if rest, ok := sidecarSuffix(vStem, sNoExt); ok {
		lang, forced, hi := parseSidecarSuffix(rest)
		if lang != "" {
			return lang, forced, hi
		}
	}
	return "en", false, false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// settledEpisodeVideo settles the series of target, whose video is not at
// its catalogued path, as a rename cut short leaves it, and returns the
// video the episode then has. The episode must still name the same file.
func (s *Service) settledEpisodeVideo(ctx context.Context, target SearchTarget) (os.FileInfo, error) {
	lock, err := fsjournal.LockMedia(ctx, s.store, fsjournal.Series(target.SeriesID))
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	if err := s.settleMedia(ctx, lock); err != nil {
		return nil, err
	}
	latest, _, _, err := s.buildEpisodeTarget(ctx, target.EpisodeID)
	if err != nil {
		return nil, err
	}
	if latest.SeriesID != target.SeriesID || latest.FileSize != target.FileSize || (target.EpisodeFileID > 0 && latest.EpisodeFileID != target.EpisodeFileID) {
		return nil, fmt.Errorf("%w: episode file changed before download", ErrStaleMediaFile)
	}
	info, err := os.Stat(latest.VideoPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoMediaFile
	}
	if err != nil {
		return nil, fmt.Errorf("stat settled video: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, ErrNoMediaFile
	}
	return info, nil
}

// sameVideo reports whether now and was describe one video, unchanged
// between them: the same file, size and modification time.
func sameVideo(now, was os.FileInfo) bool {
	return was != nil && os.SameFile(now, was) && now.Size() == was.Size() && now.ModTime().Equal(was.ModTime())
}
