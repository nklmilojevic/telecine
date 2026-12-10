package sonarrimport

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationcred"
	"github.com/nklmilojevic/telecine/internal/organizer"
)

const (
	maxAPIResponseBytes = 64 << 20 // 64 MiB safety limit per API response
	maxSonarrAPIPages   = 500
)

type apiClient struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	redactor   *config.Redactor
}

type httpStatusError struct {
	Path       string
	StatusCode int
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("GET %s returned HTTP %d", e.Path, e.StatusCode)
}

func isNotFoundError(err error) bool {
	var se *httpStatusError
	return errors.As(err, &se) && se.StatusCode == http.StatusNotFound
}

// ReadLiveAPI fetches configuration and library resources from a live Sonarr /api/v3 instance.
func ReadLiveAPI(
	ctx context.Context,
	baseURL string,
	apiKey string,
	httpClient *http.Client,
	redactor *config.Redactor,
) (Snapshot, error) {
	if redactor != nil {
		redactor = redactor.Clone()
		redactor.AddSecrets(strings.TrimSpace(apiKey))
	}
	return readLiveAPI(ctx, baseURL, apiKey, httpClient, redactor)
}

func readLiveAPI(ctx context.Context, baseURL, apiKey string, httpClient *http.Client, redactor *config.Redactor) (Snapshot, error) {
	trimmedURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmedURL == "" {
		return Snapshot{}, fmt.Errorf("sonarr URL must not be empty")
	}
	u, err := url.Parse(trimmedURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Snapshot{}, errors.New("invalid sonarr URL")
	}
	trimmedKey := strings.TrimSpace(apiKey)
	if trimmedKey == "" {
		return Snapshot{}, fmt.Errorf("sonarr API key must not be empty")
	}

	client := migrationcred.SameOriginClient(httpClient, u)

	c := &apiClient{
		baseURL:    trimmedURL,
		apiKey:     trimmedKey,
		httpClient: client,
		redactor:   redactor,
	}

	snap := Snapshot{
		Source:       "live_api",
		SonarrAPIKey: trimmedKey,
	}

	steps := []func(context.Context, *Snapshot) error{
		c.fetchRootFolders,
		c.fetchTags,
		c.fetchQualityDefinitions,
		c.fetchCustomFormats,
		c.fetchQualityProfiles,
		c.fetchNamingConfig,
		c.fetchHostAPIKey,
		c.fetchIndexers,
		c.fetchDownloadClients,
		c.fetchNotifications,
		c.fetchSeries,
		c.fetchEpisodes,
		c.fetchEpisodeFiles,
		c.fetchImportExclusions,
		c.fetchBlocklist,
		c.fetchHistory,
	}
	for _, step := range steps {
		if err := step(ctx, &snap); err != nil {
			return Snapshot{}, redactErr(c.redactor, err)
		}
	}

	for i := range snap.Warnings {
		snap.Warnings[i] = redactString(c.redactor, snap.Warnings[i])
	}

	return snap, nil
}

func (c *apiClient) getRaw(ctx context.Context, path string) ([]byte, error) {
	reqURL := c.baseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request %s: %w", path, migrationcred.SafeRequestError(err))
	}
	req.Header.Set("X-Api-Key", c.apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, migrationcred.SafeRequestError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &httpStatusError{
			Path:       path,
			StatusCode: resp.StatusCode,
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response %s: %w", path, migrationcred.SafeRequestError(err))
	}
	if int64(len(body)) > maxAPIResponseBytes {
		return nil, fmt.Errorf("response from %s exceeds %d bytes", path, maxAPIResponseBytes)
	}
	return body, nil
}

func (c *apiClient) getJSON(ctx context.Context, path string, dst any) error {
	body, err := c.getRaw(ctx, path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("decode %s JSON: %w", path, err)
	}
	return nil
}

type apiField struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

func propMapFromFields(fields []apiField) propMap {
	raw := make(map[string]any, len(fields))
	for _, f := range fields {
		if strings.TrimSpace(f.Name) != "" {
			raw[f.Name] = f.Value
		}
	}
	return newPropMapFromMap(raw)
}

type apiLanguageDTO struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type apiQualityResource struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type apiQualityModel struct {
	Quality  apiQualityResource `json:"quality"`
	Revision domain.Revision    `json:"revision"`
}

func convertAPIQualityModel(qm *apiQualityModel) domain.QualityModel {
	if qm == nil {
		return domain.NewQualityModel(domain.QualityUnknown, domain.NewRevision())
	}
	return domain.NewQualityModel(qualityByIDOrUnknown(qm.Quality.ID), qm.Revision)
}

func convertAPILanguages(dtos []apiLanguageDTO, single *apiLanguageDTO) []domain.Language {
	if len(dtos) == 0 && single != nil {
		dtos = []apiLanguageDTO{*single}
	}
	if len(dtos) == 0 {
		return []domain.Language{domain.LanguageUnknown}
	}
	out := make([]domain.Language, 0, len(dtos))
	for _, dto := range dtos {
		if l, ok := domain.LanguageByID(dto.ID); ok {
			out = append(out, l)
		} else if dto.ID != 0 || dto.Name != "" {
			out = append(out, domain.Language{ID: dto.ID, Name: dto.Name})
		}
	}
	if len(out) == 0 {
		return []domain.Language{domain.LanguageUnknown}
	}
	return out
}

func (c *apiClient) fetchRootFolders(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID         int64  `json:"id"`
		Path       string `json:"path"`
		Accessible bool   `json:"accessible"`
		FreeSpace  *int64 `json:"freeSpace"`
		TotalSpace *int64 `json:"totalSpace"`
	}
	if err := c.getJSON(ctx, "/api/v3/rootfolder", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		cp := cleanPath(r.Path)
		if cp == "" {
			continue
		}
		snap.RootFolders = append(snap.RootFolders, domain.RootFolder{
			ID:         r.ID,
			Path:       cp,
			Accessible: r.Accessible,
			FreeSpace:  r.FreeSpace,
			TotalSpace: r.TotalSpace,
		})
	}
	return nil
}

func (c *apiClient) fetchTags(ctx context.Context, snap *Snapshot) error {
	var rows []domain.Tag
	if err := c.getJSON(ctx, "/api/v3/tag", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		r.Label = strings.TrimSpace(r.Label)
		if r.Label == "" {
			continue
		}
		snap.Tags = append(snap.Tags, r)
	}
	return nil
}

func (c *apiClient) fetchQualityDefinitions(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID            int64              `json:"id"`
		Quality       apiQualityResource `json:"quality"`
		Title         string             `json:"title"`
		Weight        int                `json:"weight"`
		MinSize       float64            `json:"minSize"`
		MaxSize       *float64           `json:"maxSize"`
		PreferredSize *float64           `json:"preferredSize"`
	}
	if err := c.getJSON(ctx, "/api/v3/qualitydefinition", &rows); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return err
	}
	defaultsByQID := make(map[int]domain.QualityDefinition)
	for _, d := range domain.DefaultQualityDefinitions() {
		defaultsByQID[d.Quality.ID] = d
	}
	for _, r := range rows {
		q := qualityByIDOrUnknown(r.Quality.ID)
		def := defaultsByQID[q.ID]
		weight := r.Weight
		if weight == 0 {
			weight = def.Weight
		}
		snap.QualityDefinitions = append(snap.QualityDefinitions, domain.QualityDefinition{
			ID:            r.ID,
			Quality:       q,
			Title:         r.Title,
			GroupName:     def.GroupName,
			Weight:        weight,
			MinSize:       r.MinSize,
			MaxSize:       r.MaxSize,
			PreferredSize: r.PreferredSize,
		})
	}
	return nil
}

func (c *apiClient) fetchCustomFormats(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID                              int64  `json:"id"`
		Name                            string `json:"name"`
		IncludeCustomFormatWhenRenaming bool   `json:"includeCustomFormatWhenRenaming"`
		Specifications                  []struct {
			Name           string     `json:"name"`
			Implementation string     `json:"implementation"`
			Negate         bool       `json:"negate"`
			Required       bool       `json:"required"`
			Fields         []apiField `json:"fields"`
		} `json:"specifications"`
	}
	if err := c.getJSON(ctx, "/api/v3/customformat", &rows); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return err
	}
	for _, r := range rows {
		specs := make([]domain.CustomFormatSpecification, 0, len(r.Specifications))
		failed := false
		for _, rs := range r.Specifications {
			spec, err := convertCustomFormatSpec(rs.Implementation, rs.Name, rs.Negate, rs.Required, propMapFromFields(rs.Fields))
			if err != nil {
				snap.Warnings = append(snap.Warnings, fmt.Sprintf("custom format %q (id=%d): %v", r.Name, r.ID, err))
				failed = true
				break
			}
			specs = append(specs, domain.CustomFormatSpecification{Spec: spec})
		}
		if failed {
			continue
		}
		snap.CustomFormats = append(snap.CustomFormats, domain.CustomFormat{
			ID:                              r.ID,
			Name:                            strings.TrimSpace(r.Name),
			IncludeCustomFormatWhenRenaming: r.IncludeCustomFormatWhenRenaming,
			Specifications:                  specs,
		})
	}
	return nil
}

type apiQPItem struct {
	ID      int                 `json:"id"`
	Name    string              `json:"name"`
	Quality *apiQualityResource `json:"quality"`
	Items   []apiQPItem         `json:"items"`
	Allowed bool                `json:"allowed"`
}

func convertAPIQPItems(items []apiQPItem) []domain.QualityProfileItem {
	out := make([]domain.QualityProfileItem, 0, len(items))
	for _, it := range items {
		if it.Quality != nil && len(it.Items) == 0 {
			q := qualityByIDOrUnknown(it.Quality.ID)
			out = append(out, domain.QualityProfileItem{
				Quality: &q,
				Allowed: it.Allowed,
			})
			continue
		}
		out = append(out, domain.QualityProfileItem{
			ID:      it.ID,
			Name:    it.Name,
			Items:   convertAPIQPItems(it.Items),
			Allowed: it.Allowed,
		})
	}
	return out
}

func (c *apiClient) fetchQualityProfiles(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID                    int64           `json:"id"`
		Name                  string          `json:"name"`
		UpgradeAllowed        *bool           `json:"upgradeAllowed"`
		Cutoff                int             `json:"cutoff"`
		Items                 []apiQPItem     `json:"items"`
		MinFormatScore        int             `json:"minFormatScore"`
		CutoffFormatScore     int             `json:"cutoffFormatScore"`
		MinUpgradeFormatScore int             `json:"minUpgradeFormatScore"`
		Language              *apiLanguageDTO `json:"language"`
		FormatItems           []struct {
			ID     int64  `json:"id"`
			Format int64  `json:"format"`
			Name   string `json:"name"`
			Score  int    `json:"score"`
		} `json:"formatItems"`
	}
	if err := c.getJSON(ctx, "/api/v3/qualityprofile", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		formatItems := make([]domain.ProfileFormatItem, 0, len(r.FormatItems))
		for _, fi := range r.FormatItems {
			cfID := fi.Format
			if cfID <= 0 {
				cfID = fi.ID
			}
			formatItems = append(formatItems, domain.ProfileFormatItem{
				FormatID:   cfID,
				FormatName: fi.Name,
				Score:      fi.Score,
			})
		}
		lang := domain.LanguageOriginal
		if r.Language != nil {
			if l, ok := domain.LanguageByID(r.Language.ID); ok {
				lang = l
			}
		}
		upgAllowed := true
		if r.UpgradeAllowed != nil {
			upgAllowed = *r.UpgradeAllowed
		}
		snap.QualityProfiles = append(snap.QualityProfiles, domain.QualityProfile{
			ID:                    r.ID,
			Name:                  strings.TrimSpace(r.Name),
			UpgradeAllowed:        upgAllowed,
			Cutoff:                r.Cutoff,
			Items:                 convertAPIQPItems(r.Items),
			MinFormatScore:        r.MinFormatScore,
			CutoffFormatScore:     r.CutoffFormatScore,
			MinUpgradeFormatScore: r.MinUpgradeFormatScore,
			FormatItems:           formatItems,
			Language:              lang,
		})
	}
	return nil
}

func (c *apiClient) fetchNamingConfig(ctx context.Context, snap *Snapshot) error {
	var res struct {
		RenameEpisodes               bool   `json:"renameEpisodes"`
		ReplaceIllegalCharacters     bool   `json:"replaceIllegalCharacters"`
		ColonReplacementFormat       any    `json:"colonReplacementFormat"`
		CustomColonReplacementFormat string `json:"customColonReplacementFormat"`
		MultiEpisodeStyle            any    `json:"multiEpisodeStyle"`
		StandardEpisodeFormat        string `json:"standardEpisodeFormat"`
		DailyEpisodeFormat           string `json:"dailyEpisodeFormat"`
		AnimeEpisodeFormat           string `json:"animeEpisodeFormat"`
		SeriesFolderFormat           string `json:"seriesFolderFormat"`
		SeasonFolderFormat           string `json:"seasonFolderFormat"`
		SpecialsFolderFormat         string `json:"specialsFolderFormat"`
	}
	if err := c.getJSON(ctx, "/api/v3/config/naming", &res); err != nil {
		return err
	}
	cfg := domain.DefaultTVNamingConfig()
	cfg.RenameEpisodes = res.RenameEpisodes
	cfg.ReplaceIllegalCharacters = res.ReplaceIllegalCharacters
	cfg.ColonReplacementFormat = parseSonarrColonReplacement(res.ColonReplacementFormat)
	if strings.TrimSpace(res.CustomColonReplacementFormat) != "" {
		cfg.CustomColonReplacementFormat = res.CustomColonReplacementFormat
	}
	cfg.MultiEpisodeStyle = parseSonarrMultiEpisodeStyle(res.MultiEpisodeStyle)
	if strings.TrimSpace(res.StandardEpisodeFormat) != "" {
		cfg.StandardEpisodeFormat = res.StandardEpisodeFormat
	}
	if strings.TrimSpace(res.DailyEpisodeFormat) != "" {
		cfg.DailyEpisodeFormat = res.DailyEpisodeFormat
	}
	if strings.TrimSpace(res.AnimeEpisodeFormat) != "" {
		cfg.AnimeEpisodeFormat = res.AnimeEpisodeFormat
	}
	if strings.TrimSpace(res.SeriesFolderFormat) != "" {
		cfg.SeriesFolderFormat = res.SeriesFolderFormat
	}
	if strings.TrimSpace(res.SeasonFolderFormat) != "" {
		cfg.SeasonFolderFormat = res.SeasonFolderFormat
	}
	if strings.TrimSpace(res.SpecialsFolderFormat) != "" {
		cfg.SpecialsFolderFormat = res.SpecialsFolderFormat
	}
	snap.Naming = &cfg
	return nil
}

func (c *apiClient) fetchHostAPIKey(ctx context.Context, snap *Snapshot) error {
	var host struct {
		APIKey string `json:"apiKey"`
	}
	if err := c.getJSON(ctx, "/api/v3/config/host", &host); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return err
	}
	k := strings.TrimSpace(host.APIKey)
	if k != "" && k != maskedSecret {
		snap.SonarrAPIKey = k
	}
	return nil
}

func (c *apiClient) recordMaskedWarning(snap *Snapshot, mp *MaskedCredentialProvider) {
	if mp == nil {
		return
	}
	snap.MaskedSecretFields = append(snap.MaskedSecretFields, *mp)
	snap.Warnings = append(snap.Warnings, fmt.Sprintf(
		"%s %q (%s) returned masked secret field(s) [%s] from live API; re-enter credentials in telecine",
		mp.Kind, mp.Name, mp.Implementation, strings.Join(mp.MaskedFields, ", "),
	))
}

func (c *apiClient) fetchIndexers(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID                      int64      `json:"id"`
		Name                    string     `json:"name"`
		Fields                  []apiField `json:"fields"`
		Implementation          string     `json:"implementation"`
		ConfigContract          string     `json:"configContract"`
		Tags                    []int64    `json:"tags"`
		EnableRss               bool       `json:"enableRss"`
		EnableAutomaticSearch   bool       `json:"enableAutomaticSearch"`
		EnableInteractiveSearch bool       `json:"enableInteractiveSearch"`
		Priority                int        `json:"priority"`
	}
	if err := c.getJSON(ctx, "/api/v3/indexer", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		cfg, sp, mp := convertIndexer(
			r.ID, r.Name, r.Implementation, r.ConfigContract,
			r.EnableRss, r.EnableAutomaticSearch, r.EnableInteractiveSearch,
			r.Priority, r.Tags, propMapFromFields(r.Fields),
		)
		if sp != nil {
			snap.SkippedProviders = append(snap.SkippedProviders, *sp)
			continue
		}
		c.recordMaskedWarning(snap, mp)
		snap.Indexers = append(snap.Indexers, cfg)
	}
	return nil
}

func (c *apiClient) fetchDownloadClients(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID                       int64      `json:"id"`
		Name                     string     `json:"name"`
		Fields                   []apiField `json:"fields"`
		Implementation           string     `json:"implementation"`
		ConfigContract           string     `json:"configContract"`
		Tags                     []int64    `json:"tags"`
		Enable                   bool       `json:"enable"`
		Priority                 int        `json:"priority"`
		RemoveCompletedDownloads bool       `json:"removeCompletedDownloads"`
		RemoveFailedDownloads    bool       `json:"removeFailedDownloads"`
	}
	if err := c.getJSON(ctx, "/api/v3/downloadclient", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		cfg, sp, mp := convertDownloadClient(
			r.ID, r.Name, r.Implementation, r.ConfigContract,
			r.Enable, r.Priority, r.RemoveCompletedDownloads, r.RemoveFailedDownloads,
			r.Tags, propMapFromFields(r.Fields),
		)
		if sp != nil {
			snap.SkippedProviders = append(snap.SkippedProviders, *sp)
			continue
		}
		c.recordMaskedWarning(snap, mp)
		snap.DownloadClients = append(snap.DownloadClients, cfg)
	}
	return nil
}

func (c *apiClient) fetchNotifications(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID                            int64      `json:"id"`
		Name                          string     `json:"name"`
		Fields                        []apiField `json:"fields"`
		Implementation                string     `json:"implementation"`
		ConfigContract                string     `json:"configContract"`
		Tags                          []int64    `json:"tags"`
		OnGrab                        bool       `json:"onGrab"`
		OnDownload                    bool       `json:"onDownload"`
		OnUpgrade                     bool       `json:"onUpgrade"`
		OnRename                      bool       `json:"onRename"`
		OnSeriesAdd                   bool       `json:"onSeriesAdd"`
		OnSeriesDelete                bool       `json:"onSeriesDelete"`
		OnEpisodeFileDelete           bool       `json:"onEpisodeFileDelete"`
		OnEpisodeFileDeleteForUpgrade bool       `json:"onEpisodeFileDeleteForUpgrade"`
		OnMovieAdded                  bool       `json:"onMovieAdded"`
		OnMovieDelete                 bool       `json:"onMovieDelete"`
		OnMovieFileDelete             bool       `json:"onMovieFileDelete"`
		OnMovieFileDeleteForUpgrade   bool       `json:"onMovieFileDeleteForUpgrade"`
		OnHealthIssue                 bool       `json:"onHealthIssue"`
		IncludeHealthWarnings         bool       `json:"includeHealthWarnings"`
		OnHealthRestored              bool       `json:"onHealthRestored"`
		OnApplicationUpdate           bool       `json:"onApplicationUpdate"`
		OnManualInteractionRequired   bool       `json:"onManualInteractionRequired"`
	}
	if err := c.getJSON(ctx, "/api/v3/notification", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		triggers := domain.NotificationTriggers{
			OnGrab:                      r.OnGrab,
			OnDownload:                  r.OnDownload,
			OnUpgrade:                   r.OnUpgrade,
			OnRename:                    r.OnRename,
			OnMovieAdded:                r.OnSeriesAdd || r.OnMovieAdded,
			OnMovieDelete:               r.OnSeriesDelete || r.OnMovieDelete,
			OnMovieFileDelete:           r.OnEpisodeFileDelete || r.OnMovieFileDelete,
			OnMovieFileDeleteForUpgrade: r.OnEpisodeFileDeleteForUpgrade || r.OnMovieFileDeleteForUpgrade,
			OnHealthIssue:               r.OnHealthIssue,
			OnHealthRestored:            r.OnHealthRestored,
			OnApplicationUpdate:         r.OnApplicationUpdate,
			OnManualInteractionRequired: r.OnManualInteractionRequired,
			IncludeHealthWarnings:       r.IncludeHealthWarnings,
		}
		cfg, sp, mp := convertNotification(
			r.ID, r.Name, r.Implementation, r.ConfigContract,
			triggers, r.Tags, propMapFromFields(r.Fields),
		)
		if sp != nil {
			snap.SkippedProviders = append(snap.SkippedProviders, *sp)
			continue
		}
		c.recordMaskedWarning(snap, mp)
		snap.Notifications = append(snap.Notifications, cfg)
	}
	return nil
}

func (c *apiClient) fetchSeries(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID               int64           `json:"id"`
		TVDBID           int             `json:"tvdbId"`
		TMDBID           int             `json:"tmdbId"`
		IMDbID           string          `json:"imdbId"`
		TVMazeID         int             `json:"tvMazeId"`
		Title            string          `json:"title"`
		OriginalTitle    string          `json:"originalTitle"`
		OriginalLanguage *apiLanguageDTO `json:"originalLanguage"`
		AlternateTitles  []struct {
			Title             string `json:"title"`
			CleanTitle        string `json:"cleanTitle"`
			SeasonNumber      *int   `json:"seasonNumber"`
			SceneSeasonNumber *int   `json:"sceneSeasonNumber"`
		} `json:"alternateTitles"`
		SortTitle  string         `json:"sortTitle"`
		CleanTitle string         `json:"cleanTitle"`
		TitleSlug  string         `json:"titleSlug"`
		Status     any            `json:"status"`
		SeriesType any            `json:"seriesType"`
		Overview   string         `json:"overview"`
		Network    string         `json:"network"`
		AirTime    string         `json:"airTime"`
		Images     []domain.Image `json:"images"`
		Seasons    []struct {
			SeasonNumber int  `json:"seasonNumber"`
			Monitored    bool `json:"monitored"`
		} `json:"seasons"`
		Year              int             `json:"year"`
		Runtime           int             `json:"runtime"`
		Path              string          `json:"path"`
		RootFolderPath    string          `json:"rootFolderPath"`
		QualityProfileID  int64           `json:"qualityProfileId"`
		Monitored         bool            `json:"monitored"`
		SeasonFolder      bool            `json:"seasonFolder"`
		UseSceneNumbering bool            `json:"useSceneNumbering"`
		Certification     string          `json:"certification"`
		Genres            []string        `json:"genres"`
		Tags              []int64         `json:"tags"`
		FirstAired        *string         `json:"firstAired"`
		Added             string          `json:"added"`
		LastInfoSync      *string         `json:"lastInfoSync"`
		Ratings           json.RawMessage `json:"ratings"`
	}
	if err := c.getJSON(ctx, "/api/v3/series", &rows); err != nil {
		return err
	}

	rfPaths := make([]string, 0, len(snap.RootFolders))
	for _, rf := range snap.RootFolders {
		if rf.Path != "" {
			rfPaths = append(rfPaths, rf.Path)
		}
	}
	sort.Slice(rfPaths, func(i, j int) bool {
		return len(rfPaths[i]) > len(rfPaths[j])
	})

	for _, r := range rows {
		if r.TVDBID <= 0 {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("series %q (id=%d): missing tvdbId, skipping", r.Title, r.ID))
			continue
		}
		seriesPath := cleanPath(r.Path)
		rfPath := cleanPath(r.RootFolderPath)
		if rfPath == "" {
			rfPath = deriveRootFolderPath(seriesPath, rfPaths)
		}
		lang := domain.LanguageEnglish
		if r.OriginalLanguage != nil && r.OriginalLanguage.ID != 0 {
			if l, ok := domain.LanguageByID(r.OriginalLanguage.ID); ok {
				lang = l
			}
		}
		addedAt, okAdded := parseSonarrTime(r.Added)
		if !okAdded {
			addedAt = time.Now().UTC()
		}
		seasons := make([]domain.Season, 0, len(r.Seasons))
		for _, s := range r.Seasons {
			seasons = append(seasons, domain.Season{
				SeasonNumber: s.SeasonNumber,
				Monitored:    s.Monitored,
			})
		}
		alts := make([]domain.SeriesAltTitle, 0, len(r.AlternateTitles))
		for _, at := range r.AlternateTitles {
			trimmed := strings.TrimSpace(at.Title)
			if trimmed == "" {
				continue
			}
			clean := strings.TrimSpace(at.CleanTitle)
			if clean == "" {
				clean = organizer.CleanTitle(trimmed)
			}
			alts = append(alts, domain.SeriesAltTitle{
				Title:             trimmed,
				CleanTitle:        clean,
				SeasonNumber:      at.SeasonNumber,
				SceneSeasonNumber: at.SceneSeasonNumber,
			})
		}
		snap.Series = append(snap.Series, domain.Series{
			ID:                r.ID,
			TVDBID:            r.TVDBID,
			TMDBID:            r.TMDBID,
			IMDbID:            strings.TrimSpace(r.IMDbID),
			TVMazeID:          r.TVMazeID,
			Title:             r.Title,
			OriginalTitle:     r.OriginalTitle,
			SortTitle:         r.SortTitle,
			CleanTitle:        r.CleanTitle,
			TitleSlug:         r.TitleSlug,
			Year:              r.Year,
			Overview:          r.Overview,
			Runtime:           r.Runtime,
			Network:           r.Network,
			AirTime:           r.AirTime,
			Certification:     r.Certification,
			Status:            mapSonarrSeriesStatusAny(r.Status),
			SeriesType:        mapSonarrSeriesTypeAny(r.SeriesType),
			Monitored:         r.Monitored,
			SeasonFolder:      r.SeasonFolder,
			UseSceneNumbering: r.UseSceneNumbering,
			Path:              seriesPath,
			RootFolderPath:    rfPath,
			QualityProfileID:  r.QualityProfileID,
			OriginalLanguage:  lang,
			Genres:            r.Genres,
			Tags:              r.Tags,
			Ratings:           parseSonarrRatingsJSON(string(r.Ratings)),
			Images:            r.Images,
			FirstAired:        timePtrFromStrPtr(r.FirstAired),
			AddedAt:           addedAt,
			LastInfoSync:      timePtrFromStrPtr(r.LastInfoSync),
			Seasons:           seasons,
			AlternateTitles:   alts,
		})
	}
	return nil
}

func timePtrFromStrPtr(s *string) *time.Time {
	if s == nil {
		return nil
	}
	t, ok := parseSonarrTime(*s)
	if !ok {
		return nil
	}
	return &t
}

func (c *apiClient) fetchEpisodes(ctx context.Context, snap *Snapshot) error {
	seen := make(map[int64]struct{})
	for _, s := range snap.Series {
		var rows []struct {
			ID                         int64   `json:"id"`
			SeriesID                   int64   `json:"seriesId"`
			TVDBID                     int     `json:"tvdbId"`
			EpisodeFileID              int64   `json:"episodeFileId"`
			SeasonNumber               int     `json:"seasonNumber"`
			EpisodeNumber              int     `json:"episodeNumber"`
			AbsoluteEpisodeNumber      *int    `json:"absoluteEpisodeNumber"`
			SceneSeasonNumber          *int    `json:"sceneSeasonNumber"`
			SceneEpisodeNumber         *int    `json:"sceneEpisodeNumber"`
			SceneAbsoluteEpisodeNumber *int    `json:"sceneAbsoluteEpisodeNumber"`
			Title                      string  `json:"title"`
			Overview                   string  `json:"overview"`
			AirDate                    string  `json:"airDate"`
			AirDateUTC                 *string `json:"airDateUtc"`
			Runtime                    int     `json:"runtime"`
			Monitored                  bool    `json:"monitored"`
			FinaleType                 string  `json:"finaleType"`
		}
		path := fmt.Sprintf("/api/v3/episode?seriesId=%d", s.ID)
		if err := c.getJSON(ctx, path, &rows); err != nil {
			return err
		}
		for _, r := range rows {
			if r.ID > 0 {
				if _, dup := seen[r.ID]; dup {
					continue
				}
				seen[r.ID] = struct{}{}
			}
			seriesID := r.SeriesID
			if seriesID <= 0 {
				seriesID = s.ID
			}
			var efPtr *int64
			if r.EpisodeFileID > 0 {
				v := r.EpisodeFileID
				efPtr = &v
			}
			snap.Episodes = append(snap.Episodes, domain.Episode{
				ID:                         r.ID,
				SeriesID:                   seriesID,
				TVDBID:                     r.TVDBID,
				SeasonNumber:               r.SeasonNumber,
				EpisodeNumber:              r.EpisodeNumber,
				AbsoluteEpisodeNumber:      r.AbsoluteEpisodeNumber,
				SceneSeasonNumber:          r.SceneSeasonNumber,
				SceneEpisodeNumber:         r.SceneEpisodeNumber,
				SceneAbsoluteEpisodeNumber: r.SceneAbsoluteEpisodeNumber,
				Title:                      r.Title,
				Overview:                   r.Overview,
				AirDate:                    r.AirDate,
				AirDateUTC:                 timePtrFromStrPtr(r.AirDateUTC),
				Runtime:                    r.Runtime,
				Monitored:                  r.Monitored,
				EpisodeFileID:              efPtr,
				FinaleType:                 r.FinaleType,
			})
		}
	}
	return nil
}

type apiMediaInfo struct {
	AudioBitrate          int64   `json:"audioBitrate"`
	AudioChannels         float64 `json:"audioChannels"`
	AudioCodec            string  `json:"audioCodec"`
	AudioLanguages        string  `json:"audioLanguages"`
	VideoBitDepth         int     `json:"videoBitDepth"`
	VideoBitrate          int64   `json:"videoBitrate"`
	VideoCodec            string  `json:"videoCodec"`
	VideoFPS              float64 `json:"videoFps"`
	VideoDynamicRange     string  `json:"videoDynamicRange"`
	VideoDynamicRangeType string  `json:"videoDynamicRangeType"`
	Resolution            string  `json:"resolution"`
	RunTime               string  `json:"runTime"`
	ScanType              string  `json:"scanType"`
	Subtitles             string  `json:"subtitles"`
}

func convertAPIMediaInfo(ami *apiMediaInfo) *domain.MediaInfo {
	if ami == nil {
		return nil
	}
	mi := &domain.MediaInfo{
		SchemaRevision: 16,
		VideoFormat:    ami.VideoCodec,
		VideoBitrate:   ami.VideoBitrate,
		VideoBitDepth:  ami.VideoBitDepth,
		VideoHDRFormat: mapSonarrHDRFormat(ami.VideoDynamicRangeType),
		Resolution:     ami.Resolution,
		RuntimeSeconds: parseClockDurationSeconds(ami.RunTime),
		VideoFPS:       ami.VideoFPS,
		ScanType:       ami.ScanType,
		AudioCodec:     ami.AudioCodec,
		AudioChannels:  int(ami.AudioChannels),
	}
	if ami.Resolution != "" {
		var w, h int
		if _, err := fmt.Sscanf(ami.Resolution, "%dx%d", &w, &h); err == nil {
			mi.Width = w
			mi.Height = h
		}
	}
	if ami.AudioLanguages != "" {
		for _, part := range strings.Split(ami.AudioLanguages, "/") {
			if s := strings.TrimSpace(part); s != "" {
				mi.AudioLanguages = append(mi.AudioLanguages, s)
			}
		}
	}
	if ami.Subtitles != "" {
		for _, part := range strings.Split(ami.Subtitles, "/") {
			if s := strings.TrimSpace(part); s != "" {
				mi.Subtitles = append(mi.Subtitles, s)
			}
		}
	}
	if strings.Contains(strings.ToLower(ami.AudioCodec), "atmos") {
		mi.AudioAtmos = true
	}
	return mi
}

func (c *apiClient) fetchEpisodeFiles(ctx context.Context, snap *Snapshot) error {
	seen := make(map[int64]struct{})
	for _, s := range snap.Series {
		var rows []struct {
			ID               int64            `json:"id"`
			SeriesID         int64            `json:"seriesId"`
			SeasonNumber     int              `json:"seasonNumber"`
			RelativePath     string           `json:"relativePath"`
			Path             string           `json:"path"`
			Size             int64            `json:"size"`
			DateAdded        string           `json:"dateAdded"`
			SceneName        string           `json:"sceneName"`
			ReleaseGroup     string           `json:"releaseGroup"`
			Languages        []apiLanguageDTO `json:"languages"`
			Language         *apiLanguageDTO  `json:"language"`
			Quality          *apiQualityModel `json:"quality"`
			IndexerFlags     int              `json:"indexerFlags"`
			MediaInfo        *apiMediaInfo    `json:"mediaInfo"`
			OriginalFilePath string           `json:"originalFilePath"`
		}
		path := fmt.Sprintf("/api/v3/episodefile?seriesId=%d", s.ID)
		if err := c.getJSON(ctx, path, &rows); err != nil {
			return err
		}
		for _, r := range rows {
			if r.ID > 0 {
				if _, dup := seen[r.ID]; dup {
					continue
				}
				seen[r.ID] = struct{}{}
			}
			seriesID := r.SeriesID
			if seriesID <= 0 {
				seriesID = s.ID
			}
			addedAt, ok := parseSonarrTime(r.DateAdded)
			if !ok {
				addedAt = time.Now().UTC()
			}
			relPath := r.RelativePath
			if relPath == "" && r.Path != "" {
				relPath = filepath.Base(r.Path)
			}
			snap.EpisodeFiles = append(snap.EpisodeFiles, domain.EpisodeFile{
				ID:               r.ID,
				SeriesID:         seriesID,
				SeasonNumber:     r.SeasonNumber,
				RelativePath:     relPath,
				Path:             cleanPath(r.Path),
				Size:             r.Size,
				DateAdded:        addedAt,
				OriginalFilePath: r.OriginalFilePath,
				SceneName:        r.SceneName,
				ReleaseGroup:     r.ReleaseGroup,
				Quality:          convertAPIQualityModel(r.Quality),
				Languages:        convertAPILanguages(r.Languages, r.Language),
				IndexerFlags:     domain.IndexerFlag(r.IndexerFlags),
				MediaInfo:        convertAPIMediaInfo(r.MediaInfo),
			})
		}
	}
	return nil
}

func (c *apiClient) fetchImportExclusions(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID     int64  `json:"id"`
		TVDBID int    `json:"tvdbId"`
		Title  string `json:"title"`
	}
	if err := c.getJSON(ctx, "/api/v3/importlistexclusion", &rows); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return err
	}
	for _, r := range rows {
		if r.TVDBID <= 0 {
			continue
		}
		snap.ImportExclusions = append(snap.ImportExclusions, domain.SeriesImportExclusion{
			ID:     r.ID,
			TVDBID: r.TVDBID,
			Title:  strings.TrimSpace(r.Title),
		})
	}
	return nil
}

func (c *apiClient) fetchBlocklist(ctx context.Context, snap *Snapshot) error {
	const pageSize = 200
	var (
		prevDigest [sha256.Size]byte
		hasPrev    bool
	)
	seenIDs := make(map[int64]struct{})
	for page := 1; ; page++ {
		if page > maxSonarrAPIPages {
			return fmt.Errorf("sonarr /api/v3/blocklist pagination exceeded %d-page safety limit; import a Sonarr backup ZIP or offline database instead", maxSonarrAPIPages)
		}
		var resp struct {
			Page         int `json:"page"`
			PageSize     int `json:"pageSize"`
			TotalRecords int `json:"totalRecords"`
			Records      []struct {
				ID              int64            `json:"id"`
				SeriesID        int64            `json:"seriesId"`
				EpisodeIDs      []int64          `json:"episodeIds"`
				SourceTitle     string           `json:"sourceTitle"`
				Languages       []apiLanguageDTO `json:"languages"`
				Language        *apiLanguageDTO  `json:"language"`
				Quality         *apiQualityModel `json:"quality"`
				Date            string           `json:"date"`
				PublishedDate   *string          `json:"publishedDate"`
				Protocol        string           `json:"protocol"`
				Indexer         string           `json:"indexer"`
				IndexerFlags    int              `json:"indexerFlags"`
				TorrentInfoHash string           `json:"torrentInfoHash"`
				Message         string           `json:"message"`
			} `json:"records"`
		}
		path := fmt.Sprintf("/api/v3/blocklist?page=%d&pageSize=%d", page, pageSize)
		raw, err := c.getRaw(ctx, path)
		if err != nil {
			if isNotFoundError(err) {
				return nil
			}
			return err
		}
		digest := sha256.Sum256(raw)
		if hasPrev && digest == prevDigest {
			return fmt.Errorf("sonarr /api/v3/blocklist pagination repeated identical page %d without progress", page)
		}
		prevDigest = digest
		hasPrev = true
		if err := json.Unmarshal(raw, &resp); err != nil {
			return fmt.Errorf("decode %s JSON: %w", path, err)
		}
		positiveIDs := 0
		newIDs := 0
		for _, r := range resp.Records {
			if r.ID > 0 {
				positiveIDs++
				if _, seen := seenIDs[r.ID]; !seen {
					seenIDs[r.ID] = struct{}{}
					newIDs++
				}
			}
			if r.SeriesID <= 0 {
				continue
			}
			dt, ok := parseSonarrTime(r.Date)
			if !ok {
				dt = time.Now().UTC()
			}
			snap.Blocklist = append(snap.Blocklist, SeriesBlocklistItem{
				ID:              r.ID,
				SeriesID:        r.SeriesID,
				EpisodeIDs:      r.EpisodeIDs,
				SourceTitle:     r.SourceTitle,
				Quality:         convertAPIQualityModel(r.Quality),
				Languages:       convertAPILanguages(r.Languages, r.Language),
				Protocol:        mapSonarrProtocolString(r.Protocol),
				Indexer:         r.Indexer,
				IndexerFlags:    domain.IndexerFlag(r.IndexerFlags),
				TorrentInfoHash: r.TorrentInfoHash,
				Message:         r.Message,
				PublishedDate:   timePtrFromStrPtr(r.PublishedDate),
				Date:            dt,
			})
		}
		if len(resp.Records) > 0 && positiveIDs > 0 && newIDs == 0 {
			return fmt.Errorf("sonarr /api/v3/blocklist pagination made no progress on page %d", page)
		}
		if len(resp.Records) == 0 || page*pageSize >= resp.TotalRecords {
			break
		}
	}
	return nil
}

func (c *apiClient) fetchHistory(ctx context.Context, snap *Snapshot) error {
	const pageSize = 200
	skipped := 0
	var (
		prevDigest [sha256.Size]byte
		hasPrev    bool
	)
	seenIDs := make(map[int64]struct{})
	for page := 1; ; page++ {
		if page > maxSonarrAPIPages {
			return fmt.Errorf("sonarr /api/v3/history pagination exceeded %d-page safety limit; import a Sonarr backup ZIP or offline database instead", maxSonarrAPIPages)
		}
		var resp struct {
			Page         int `json:"page"`
			PageSize     int `json:"pageSize"`
			TotalRecords int `json:"totalRecords"`
			Records      []struct {
				ID          int64             `json:"id"`
				SeriesID    int64             `json:"seriesId"`
				EpisodeID   *int64            `json:"episodeId"`
				SourceTitle string            `json:"sourceTitle"`
				Languages   []apiLanguageDTO  `json:"languages"`
				Language    *apiLanguageDTO   `json:"language"`
				Quality     *apiQualityModel  `json:"quality"`
				Date        string            `json:"date"`
				DownloadID  string            `json:"downloadId"`
				EventType   string            `json:"eventType"`
				Data        map[string]string `json:"data"`
			} `json:"records"`
		}
		path := fmt.Sprintf("/api/v3/history?page=%d&pageSize=%d", page, pageSize)
		raw, err := c.getRaw(ctx, path)
		if err != nil {
			if isNotFoundError(err) {
				return nil
			}
			return err
		}
		digest := sha256.Sum256(raw)
		if hasPrev && digest == prevDigest {
			return fmt.Errorf("sonarr /api/v3/history pagination repeated identical page %d without progress", page)
		}
		prevDigest = digest
		hasPrev = true
		if err := json.Unmarshal(raw, &resp); err != nil {
			return fmt.Errorf("decode %s JSON: %w", path, err)
		}
		positiveIDs := 0
		newIDs := 0
		for _, r := range resp.Records {
			if r.ID > 0 {
				positiveIDs++
				if _, seen := seenIDs[r.ID]; !seen {
					seenIDs[r.ID] = struct{}{}
					newIDs++
				}
			}
			evType, ok := mapSonarrHistoryEventTypeString(r.EventType)
			if !ok {
				skipped++
				continue
			}
			if r.SeriesID <= 0 {
				continue
			}
			dt, okDate := parseSonarrTime(r.Date)
			if !okDate {
				dt = time.Now().UTC()
			}
			var epPtr *int64
			if r.EpisodeID != nil && *r.EpisodeID > 0 {
				v := *r.EpisodeID
				epPtr = &v
			}
			snap.History = append(snap.History, SeriesHistoryEvent{
				ID:          r.ID,
				SeriesID:    r.SeriesID,
				EpisodeID:   epPtr,
				SourceTitle: r.SourceTitle,
				Quality:     convertAPIQualityModel(r.Quality),
				Languages:   convertAPILanguages(r.Languages, r.Language),
				EventType:   evType,
				DownloadID:  r.DownloadID,
				Data:        r.Data,
				Date:        dt,
			})
		}
		if len(resp.Records) > 0 && positiveIDs > 0 && newIDs == 0 {
			return fmt.Errorf("sonarr /api/v3/history pagination made no progress on page %d", page)
		}
		if len(resp.Records) == 0 || page*pageSize >= resp.TotalRecords {
			break
		}
	}
	if skipped > 0 {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("skipped %d history events with unsupported Sonarr eventType", skipped))
	}
	return nil
}
