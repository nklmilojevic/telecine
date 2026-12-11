package radarrimport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/migrationcred"
	"github.com/nklmilojevic/telecine/internal/organizer"
)

const maxAPIResponseBytes = 64 << 20 // 64 MiB safety limit per API response

// APIClientOption configures ReadLiveAPI behavior.
type APIClientOption func(*apiClient)

// WithHTTPClient overrides the HTTP client used by ReadLiveAPI.
func WithHTTPClient(c *http.Client) APIClientOption {
	return func(ac *apiClient) {
		if c != nil {
			ac.httpClient = c
		}
	}
}

type apiClient struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
}

// ReadLiveAPI fetches configuration and library resources from a live Radarr /api/v3 instance.
func ReadLiveAPI(ctx context.Context, baseURL, apiKey string, includeHistory bool, opts ...APIClientOption) (Snapshot, error) {
	trimmedURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmedURL == "" {
		return Snapshot{}, fmt.Errorf("radarr URL must not be empty")
	}
	u, err := url.Parse(trimmedURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Snapshot{}, fmt.Errorf("invalid radarr URL")
	}
	trimmedKey := strings.TrimSpace(apiKey)
	if trimmedKey == "" {
		return Snapshot{}, fmt.Errorf("radarr API key must not be empty")
	}

	c := &apiClient{
		baseURL: trimmedURL,
		apiKey:  trimmedKey,
	}
	for _, opt := range opts {
		opt(c)
	}
	c.httpClient = migrationcred.SameOriginClient(c.httpClient, u)

	snap := Snapshot{
		Source:       "live_api",
		RadarrAPIKey: trimmedKey,
	}

	if err := c.fetchRootFolders(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchTags(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchQualityDefinitions(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchCustomFormats(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchQualityProfiles(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchNamingConfig(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchMediaManagementConfig(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	c.tryFetchHostAPIKey(ctx, &snap)
	if err := c.fetchRemotePathMappings(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchIndexers(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchDownloadClients(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchNotifications(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchMovies(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchMovieFiles(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchExclusions(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if err := c.fetchBlocklist(ctx, &snap); err != nil {
		return Snapshot{}, err
	}
	if includeHistory {
		if err := c.fetchHistory(ctx, &snap); err != nil {
			return Snapshot{}, err
		}
	}

	return snap, nil
}

func (c *apiClient) getJSON(ctx context.Context, path string, dst any) error {
	reqURL := c.baseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return fmt.Errorf("build request %s: %w", path, migrationcred.SafeRequestError(err))
	}
	req.Header.Set("X-Api-Key", c.apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", path, migrationcred.SafeRequestError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GET %s returned HTTP %d", path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read response %s: %w", path, migrationcred.SafeRequestError(err))
	}
	if int64(len(body)) > maxAPIResponseBytes {
		return fmt.Errorf("response from %s exceeds %d bytes", path, maxAPIResponseBytes)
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

func convertAPILanguages(dtos []apiLanguageDTO) []domain.Language {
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
		ID                    int64          `json:"id"`
		Name                  string         `json:"name"`
		UpgradeAllowed        bool           `json:"upgradeAllowed"`
		Cutoff                int            `json:"cutoff"`
		Items                 []apiQPItem    `json:"items"`
		MinFormatScore        int            `json:"minFormatScore"`
		CutoffFormatScore     int            `json:"cutoffFormatScore"`
		MinUpgradeFormatScore int            `json:"minUpgradeFormatScore"`
		Language              apiLanguageDTO `json:"language"`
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
		lang, ok := domain.LanguageByID(r.Language.ID)
		if !ok {
			lang = domain.LanguageOriginal
		}
		snap.QualityProfiles = append(snap.QualityProfiles, domain.QualityProfile{
			ID:                    r.ID,
			Name:                  strings.TrimSpace(r.Name),
			UpgradeAllowed:        r.UpgradeAllowed,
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
		RenameMovies             bool   `json:"renameMovies"`
		ReplaceIllegalCharacters bool   `json:"replaceIllegalCharacters"`
		ColonReplacementFormat   any    `json:"colonReplacementFormat"`
		StandardMovieFormat      string `json:"standardMovieFormat"`
		MovieFolderFormat        string `json:"movieFolderFormat"`
	}
	if err := c.getJSON(ctx, "/api/v3/config/naming", &res); err != nil {
		return err
	}
	cfg := organizer.DefaultNamingConfig()
	cfg.RenameMovies = res.RenameMovies
	cfg.ReplaceIllegalCharacters = res.ReplaceIllegalCharacters
	cfg.ColonReplacementFormat = parseRadarrColonReplacement(res.ColonReplacementFormat)
	if strings.TrimSpace(res.StandardMovieFormat) != "" {
		cfg.StandardMovieFormat = res.StandardMovieFormat
	}
	if strings.TrimSpace(res.MovieFolderFormat) != "" {
		cfg.MovieFolderFormat = res.MovieFolderFormat
	}
	snap.Naming = &cfg
	return nil
}

func (c *apiClient) fetchMediaManagementConfig(ctx context.Context, snap *Snapshot) error {
	var res struct {
		AutoUnmonitorPreviouslyDownloadedMovies bool   `json:"autoUnmonitorPreviouslyDownloadedMovies"`
		RecycleBin                              string `json:"recycleBin"`
		RecycleBinCleanupDays                   int    `json:"recycleBinCleanupDays"`
		DownloadPropersAndRepacks               string `json:"downloadPropersAndRepacks"`
		CreateEmptyMovieFolders                 bool   `json:"createEmptyMovieFolders"`
		DeleteEmptyFolders                      bool   `json:"deleteEmptyFolders"`
		FileDate                                string `json:"fileDate"`
		RescanAfterRefresh                      string `json:"rescanAfterRefresh"`
		AutoRenameFolders                       bool   `json:"autoRenameFolders"`
		PathsDefaultStatic                      bool   `json:"pathsDefaultStatic"`
		SetPermissionsLinux                     bool   `json:"setPermissionsLinux"`
		ChmodFolder                             string `json:"chmodFolder"`
		ChownGroup                              string `json:"chownGroup"`
		SkipFreeSpaceCheckWhenImporting         bool   `json:"skipFreeSpaceCheckWhenImporting"`
		MinimumFreeSpaceWhenImporting           int64  `json:"minimumFreeSpaceWhenImporting"`
		CopyUsingHardlinks                      bool   `json:"copyUsingHardlinks"`
		UseScriptImport                         bool   `json:"useScriptImport"`
		ScriptImportPath                        string `json:"scriptImportPath"`
		ImportExtraFiles                        bool   `json:"importExtraFiles"`
		ExtraFileExtensions                     string `json:"extraFileExtensions"`
		EnableMediaInfo                         bool   `json:"enableMediaInfo"`
	}
	if err := c.getJSON(ctx, "/api/v3/config/mediamanagement", &res); err != nil {
		return err
	}
	mm := defaultMediaManagementSnapshot()
	mm.AutoUnmonitorPreviouslyDownloadedMovies = res.AutoUnmonitorPreviouslyDownloadedMovies
	mm.RecycleBin = res.RecycleBin
	mm.RecycleBinPath = res.RecycleBin
	mm.RecycleBinCleanupDays = res.RecycleBinCleanupDays
	mm.DownloadPropersAndRepacks = mapRadarrMediaManagementEnum(res.DownloadPropersAndRepacks, "preferAndUpgrade", "doNotUpgrade", "doNotPrefer")
	mm.CreateEmptyMovieFolders = res.CreateEmptyMovieFolders
	mm.DeleteEmptyFolders = res.DeleteEmptyFolders
	mm.FileDate = mapRadarrMediaManagementEnum(res.FileDate, "none", "cinemas", "release")
	mm.RescanAfterRefresh = mapRadarrMediaManagementEnum(res.RescanAfterRefresh, "always", "afterManual", "never")
	mm.AutoRenameFolders = res.AutoRenameFolders
	mm.PathsDefaultStatic = res.PathsDefaultStatic
	mm.SetPermissionsLinux = res.SetPermissionsLinux
	if res.ChmodFolder != "" {
		mm.ChmodFolder = res.ChmodFolder
	}
	mm.ChownGroup = res.ChownGroup
	mm.SkipFreeSpaceCheckWhenImporting = res.SkipFreeSpaceCheckWhenImporting
	mm.MinimumFreeSpaceWhenImporting = res.MinimumFreeSpaceWhenImporting
	mm.CopyUsingHardlinks = res.CopyUsingHardlinks
	hl := res.CopyUsingHardlinks
	mm.HardlinkEnabled = &hl
	mm.UseScriptImport = res.UseScriptImport
	mm.ScriptImportPath = res.ScriptImportPath
	mm.ImportExtraFiles = res.ImportExtraFiles
	if res.ExtraFileExtensions != "" {
		mm.ExtraFileExtensions = res.ExtraFileExtensions
	}
	mm.EnableMediaInfo = res.EnableMediaInfo
	snap.MediaManagement = &mm
	return nil
}

func (c *apiClient) tryFetchHostAPIKey(ctx context.Context, snap *Snapshot) {
	var host struct {
		APIKey string `json:"apiKey"`
	}
	if err := c.getJSON(ctx, "/api/v3/config/host", &host); err == nil {
		k := strings.TrimSpace(host.APIKey)
		if k != "" && k != maskedSecret {
			snap.RadarrAPIKey = k
		}
	}
}

func (c *apiClient) fetchRemotePathMappings(ctx context.Context, snap *Snapshot) error {
	var rows []domain.RemotePathMapping
	if err := c.getJSON(ctx, "/api/v3/remotepathmapping", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		r.Host = strings.TrimSpace(r.Host)
		r.RemotePath = strings.TrimSpace(r.RemotePath)
		r.LocalPath = strings.TrimSpace(r.LocalPath)
		snap.RemotePathMappings = append(snap.RemotePathMappings, r)
	}
	return nil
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
		if mp != nil {
			snap.MaskedSecretProviders = append(snap.MaskedSecretProviders, *mp)
		}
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
		if mp != nil {
			snap.MaskedSecretProviders = append(snap.MaskedSecretProviders, *mp)
		}
		snap.DownloadClients = append(snap.DownloadClients, cfg)
	}
	return nil
}

func (c *apiClient) fetchNotifications(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID                          int64      `json:"id"`
		Name                        string     `json:"name"`
		Fields                      []apiField `json:"fields"`
		Implementation              string     `json:"implementation"`
		ConfigContract              string     `json:"configContract"`
		Tags                        []int64    `json:"tags"`
		OnGrab                      bool       `json:"onGrab"`
		OnDownload                  bool       `json:"onDownload"`
		OnUpgrade                   bool       `json:"onUpgrade"`
		OnRename                    bool       `json:"onRename"`
		OnMovieAdded                bool       `json:"onMovieAdded"`
		OnMovieDelete               bool       `json:"onMovieDelete"`
		OnMovieFileDelete           bool       `json:"onMovieFileDelete"`
		OnMovieFileDeleteForUpgrade bool       `json:"onMovieFileDeleteForUpgrade"`
		OnHealthIssue               bool       `json:"onHealthIssue"`
		IncludeHealthWarnings       bool       `json:"includeHealthWarnings"`
		OnHealthRestored            bool       `json:"onHealthRestored"`
		OnApplicationUpdate         bool       `json:"onApplicationUpdate"`
		OnManualInteractionRequired bool       `json:"onManualInteractionRequired"`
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
			OnMovieAdded:                r.OnMovieAdded,
			OnMovieDelete:               r.OnMovieDelete,
			OnMovieFileDelete:           r.OnMovieFileDelete,
			OnMovieFileDeleteForUpgrade: r.OnMovieFileDeleteForUpgrade,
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
		if mp != nil {
			snap.MaskedSecretProviders = append(snap.MaskedSecretProviders, *mp)
		}
		snap.Notifications = append(snap.Notifications, cfg)
	}
	return nil
}

func (c *apiClient) fetchMovies(ctx context.Context, snap *Snapshot) error {
	var rows []struct {
		ID               int64          `json:"id"`
		Title            string         `json:"title"`
		OriginalTitle    string         `json:"originalTitle"`
		OriginalLanguage apiLanguageDTO `json:"originalLanguage"`
		AlternateTitles  []struct {
			SourceType string `json:"sourceType"`
			Title      string `json:"title"`
			CleanTitle string `json:"cleanTitle"`
		} `json:"alternateTitles"`
		SecondaryYear       *int            `json:"secondaryYear"`
		SortTitle           string          `json:"sortTitle"`
		Status              string          `json:"status"`
		Overview            string          `json:"overview"`
		InCinemas           *string         `json:"inCinemas"`
		PhysicalRelease     *string         `json:"physicalRelease"`
		DigitalRelease      *string         `json:"digitalRelease"`
		Images              []domain.Image  `json:"images"`
		Website             string          `json:"website"`
		Year                int             `json:"year"`
		YouTubeTrailerID    string          `json:"youTubeTrailerId"`
		Studio              string          `json:"studio"`
		Path                string          `json:"path"`
		QualityProfileID    int64           `json:"qualityProfileId"`
		MovieFileID         int64           `json:"movieFileId"`
		Monitored           bool            `json:"monitored"`
		MinimumAvailability string          `json:"minimumAvailability"`
		Runtime             int             `json:"runtime"`
		CleanTitle          string          `json:"cleanTitle"`
		IMDbID              string          `json:"imdbId"`
		TMDBID              int             `json:"tmdbId"`
		RootFolderPath      string          `json:"rootFolderPath"`
		Certification       string          `json:"certification"`
		Genres              []string        `json:"genres"`
		Tags                []int64         `json:"tags"`
		Added               string          `json:"added"`
		Ratings             *domain.Ratings `json:"ratings"`
		Collection          *struct {
			Title  string `json:"title"`
			TMDBID int    `json:"tmdbId"`
		} `json:"collection"`
		Popularity     float64 `json:"popularity"`
		LastSearchTime *string `json:"lastSearchTime"`
	}
	if err := c.getJSON(ctx, "/api/v3/movie", &rows); err != nil {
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
		if r.TMDBID <= 0 {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("movie %q (id=%d): missing tmdbId, skipping", r.Title, r.ID))
			continue
		}
		moviePath := cleanPath(r.Path)
		rfPath := cleanPath(r.RootFolderPath)
		if rfPath == "" {
			rfPath = deriveRootFolderPath(moviePath, rfPaths)
		}
		lang, ok := domain.LanguageByID(r.OriginalLanguage.ID)
		if !ok {
			lang = domain.LanguageEnglish
		}
		var mfPtr *int64
		if r.MovieFileID > 0 {
			v := r.MovieFileID
			mfPtr = &v
		}
		var colPtr *domain.Collection
		if r.Collection != nil && r.Collection.TMDBID > 0 {
			colPtr = &domain.Collection{
				TMDBID: r.Collection.TMDBID,
				Title:  r.Collection.Title,
			}
		}
		var ratings domain.Ratings
		if r.Ratings != nil {
			ratings = *r.Ratings
		}
		addedAt, okAdded := parseRadarrTime(r.Added)
		if !okAdded {
			addedAt = time.Now().UTC()
		}
		alts := make([]domain.MovieAltTitle, 0, len(r.AlternateTitles))
		for _, at := range r.AlternateTitles {
			alts = append(alts, domain.MovieAltTitle{
				SourceType: mapRadarrAltTitleSourceString(at.SourceType),
				Title:      at.Title,
				CleanTitle: at.CleanTitle,
			})
		}

		snap.Movies = append(snap.Movies, domain.Movie{
			ID:                  r.ID,
			TMDBID:              r.TMDBID,
			IMDbID:              strings.TrimSpace(r.IMDbID),
			Title:               r.Title,
			OriginalTitle:       r.OriginalTitle,
			SortTitle:           r.SortTitle,
			CleanTitle:          r.CleanTitle,
			Year:                r.Year,
			SecondaryYear:       r.SecondaryYear,
			Overview:            r.Overview,
			Runtime:             r.Runtime,
			Status:              mapRadarrMovieStatusString(r.Status),
			MinimumAvailability: mapRadarrMovieStatusString(r.MinimumAvailability),
			Monitored:           r.Monitored,
			Path:                moviePath,
			RootFolderPath:      rfPath,
			QualityProfileID:    r.QualityProfileID,
			MovieFileID:         mfPtr,
			Collection:          colPtr,
			OriginalLanguage:    lang,
			Genres:              r.Genres,
			Certification:       r.Certification,
			Studio:              r.Studio,
			Website:             r.Website,
			YouTubeTrailerID:    r.YouTubeTrailerID,
			Popularity:          r.Popularity,
			Ratings:             ratings,
			Images:              r.Images,
			AlternateTitles:     alts,
			Tags:                r.Tags,
			InCinemas:           timePtrFromStrPtr(r.InCinemas),
			PhysicalRelease:     timePtrFromStrPtr(r.PhysicalRelease),
			DigitalRelease:      timePtrFromStrPtr(r.DigitalRelease),
			AddedAt:             addedAt,
			LastSearchTime:      timePtrFromStrPtr(r.LastSearchTime),
		})
	}
	return nil
}

func timePtrFromStrPtr(s *string) *time.Time {
	if s == nil {
		return nil
	}
	t, ok := parseRadarrTime(*s)
	if !ok {
		return nil
	}
	return &t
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
		VideoHDRFormat: mapRadarrHDRFormat(ami.VideoDynamicRangeType),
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

func (c *apiClient) fetchMovieFiles(ctx context.Context, snap *Snapshot) error {
	if len(snap.Movies) == 0 {
		return nil
	}
	const batchSize = 50
	seen := make(map[int64]struct{})

	for start := 0; start < len(snap.Movies); start += batchSize {
		end := min(start+batchSize, len(snap.Movies))
		q := url.Values{}
		for _, m := range snap.Movies[start:end] {
			q.Add("movieId", strconv.FormatInt(m.ID, 10))
		}
		var rows []struct {
			ID               int64            `json:"id"`
			MovieID          int64            `json:"movieId"`
			RelativePath     string           `json:"relativePath"`
			Path             string           `json:"path"`
			Size             int64            `json:"size"`
			DateAdded        string           `json:"dateAdded"`
			SceneName        string           `json:"sceneName"`
			ReleaseGroup     string           `json:"releaseGroup"`
			Edition          string           `json:"edition"`
			Languages        []apiLanguageDTO `json:"languages"`
			Quality          *apiQualityModel `json:"quality"`
			IndexerFlags     int              `json:"indexerFlags"`
			MediaInfo        *apiMediaInfo    `json:"mediaInfo"`
			OriginalFilePath string           `json:"originalFilePath"`
		}
		if err := c.getJSON(ctx, "/api/v3/moviefile?"+q.Encode(), &rows); err != nil {
			return err
		}
		for _, r := range rows {
			if r.ID > 0 {
				if _, dup := seen[r.ID]; dup {
					continue
				}
				seen[r.ID] = struct{}{}
			}
			addedAt, ok := parseRadarrTime(r.DateAdded)
			if !ok {
				addedAt = time.Now().UTC()
			}
			relPath := r.RelativePath
			if relPath == "" && r.Path != "" {
				relPath = filepath.Base(r.Path)
			}
			snap.MovieFiles = append(snap.MovieFiles, domain.MovieFile{
				ID:               r.ID,
				MovieID:          r.MovieID,
				RelativePath:     relPath,
				Path:             cleanPath(r.Path),
				Size:             r.Size,
				DateAdded:        addedAt,
				OriginalFilePath: r.OriginalFilePath,
				SceneName:        r.SceneName,
				ReleaseGroup:     r.ReleaseGroup,
				Edition:          r.Edition,
				Quality:          convertAPIQualityModel(r.Quality),
				Languages:        convertAPILanguages(r.Languages),
				IndexerFlags:     domain.IndexerFlag(r.IndexerFlags),
				MediaInfo:        convertAPIMediaInfo(r.MediaInfo),
			})
		}
	}
	return nil
}

func (c *apiClient) fetchExclusions(ctx context.Context, snap *Snapshot) error {
	var rows []domain.ImportExclusion
	if err := c.getJSON(ctx, "/api/v3/exclusions", &rows); err != nil {
		return err
	}
	for _, r := range rows {
		r.MovieTitle = strings.TrimSpace(r.MovieTitle)
		snap.ImportExclusions = append(snap.ImportExclusions, r)
	}
	return nil
}

func (c *apiClient) fetchBlocklist(ctx context.Context, snap *Snapshot) error {
	const pageSize = 200
	for page := 1; ; page++ {
		var resp struct {
			Page         int `json:"page"`
			PageSize     int `json:"pageSize"`
			TotalRecords int `json:"totalRecords"`
			Records      []struct {
				ID          int64            `json:"id"`
				MovieID     int64            `json:"movieId"`
				SourceTitle string           `json:"sourceTitle"`
				Languages   []apiLanguageDTO `json:"languages"`
				Quality     *apiQualityModel `json:"quality"`
				Date        string           `json:"date"`
				Protocol    string           `json:"protocol"`
				Indexer     string           `json:"indexer"`
				Message     string           `json:"message"`
			} `json:"records"`
		}
		path := fmt.Sprintf("/api/v3/blocklist?page=%d&pageSize=%d", page, pageSize)
		if err := c.getJSON(ctx, path, &resp); err != nil {
			return err
		}
		for _, r := range resp.Records {
			if r.MovieID <= 0 {
				continue
			}
			dt, ok := parseRadarrTime(r.Date)
			if !ok {
				dt = time.Now().UTC()
			}
			snap.Blocklist = append(snap.Blocklist, domain.BlocklistItem{
				ID:          r.ID,
				MovieID:     r.MovieID,
				SourceTitle: r.SourceTitle,
				Quality:     convertAPIQualityModel(r.Quality),
				Languages:   convertAPILanguages(r.Languages),
				Protocol:    mapRadarrProtocolString(r.Protocol),
				Indexer:     r.Indexer,
				Message:     r.Message,
				Date:        dt,
			})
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
	for page := 1; ; page++ {
		var resp struct {
			Page         int `json:"page"`
			PageSize     int `json:"pageSize"`
			TotalRecords int `json:"totalRecords"`
			Records      []struct {
				ID          int64             `json:"id"`
				MovieID     int64             `json:"movieId"`
				SourceTitle string            `json:"sourceTitle"`
				Languages   []apiLanguageDTO  `json:"languages"`
				Quality     *apiQualityModel  `json:"quality"`
				Date        string            `json:"date"`
				DownloadID  string            `json:"downloadId"`
				EventType   string            `json:"eventType"`
				Data        map[string]string `json:"data"`
			} `json:"records"`
		}
		path := fmt.Sprintf("/api/v3/history?page=%d&pageSize=%d", page, pageSize)
		if err := c.getJSON(ctx, path, &resp); err != nil {
			return err
		}
		for _, r := range resp.Records {
			evType, ok := mapRadarrHistoryEventTypeString(r.EventType)
			if !ok {
				skipped++
				continue
			}
			dt, okDate := parseRadarrTime(r.Date)
			if !okDate {
				dt = time.Now().UTC()
			}
			mid := r.MovieID
			snap.History = append(snap.History, domain.HistoryEvent{
				ID:          r.ID,
				MovieID:     &mid,
				SourceTitle: r.SourceTitle,
				Quality:     convertAPIQualityModel(r.Quality),
				Languages:   convertAPILanguages(r.Languages),
				EventType:   evType,
				DownloadID:  r.DownloadID,
				Data:        r.Data,
				Date:        dt,
			})
		}
		if len(resp.Records) == 0 || page*pageSize >= resp.TotalRecords {
			break
		}
	}
	if skipped > 0 {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("skipped %d history events with unsupported Radarr eventType", skipped))
	}
	return nil
}
