package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nklmilojevic/telecine/internal/api/prowlarr"
	"github.com/nklmilojevic/telecine/internal/api/sonarr"
	v3 "github.com/nklmilojevic/telecine/internal/api/v3"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/organizer"
	_ "github.com/nklmilojevic/telecine/internal/platform"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
	"github.com/nklmilojevic/telecine/internal/webui"
)

var (
	version   = "0.1.0-dev"
	commit    = "unknown"
	buildDate = "unknown"
)

const defaultShutdownTimeout = 15 * time.Second

type serveOptions struct {
	configPath string
	host       string
	port       int
	dataDir    string

	configSet  bool
	hostSet    bool
	portSet    bool
	dataDirSet bool
}

func main() {
	os.Exit(runMain())
}

func runMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.LookupEnv)
}

func run(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	lookupEnv func(string) (string, bool),
) int {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}

	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "serve":
		opts, err := parseServeOptions(args[1:], stderr)
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			_, _ = fmt.Fprintf(stderr, "telecine serve: %v\n", err)
			return 2
		}
		if err := runServe(ctx, opts, stdout, lookupEnv); err != nil {
			_, _ = fmt.Fprintf(stderr, "telecine serve: %v\n", err)
			return 1
		}
		return 0

	case "import-radarr":
		return runImportRadarrCmd(ctx, args[1:], stdout, stderr, lookupEnv)

	case "import-sonarr":
		return runImportSonarrCmd(ctx, args[1:], stdout, stderr, lookupEnv)

	case "import-prowlarr":
		return runImportProwlarrCmd(ctx, args[1:], stdout, stderr, lookupEnv)

	case "import-bazarr":
		return runImportBazarrCmd(ctx, args[1:], stdout, stderr, lookupEnv)

	case "doctor":
		return runDoctorCmd(ctx, args[1:], stdout, stderr, lookupEnv)

	case "version":
		if len(args) > 1 {
			_, _ = fmt.Fprintf(stderr, "telecine version: unexpected arguments: %s\n", strings.Join(args[1:], " "))
			return 2
		}
		printVersion(stdout)
		return 0

	case "help", "-h", "--help":
		printUsage(stdout)
		return 0

	default:
		_, _ = fmt.Fprintf(stderr, "unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage: telecine <command> [flags]

Commands:
  serve            Start the telecine HTTP server and automation scheduler
  import-radarr    Migrate configuration and library data from Radarr
  import-sonarr    Migrate configuration and series library data from Sonarr
  import-prowlarr  Migrate indexers, proxies, and clients from Prowlarr
  import-bazarr    Migrate subtitle profiles, providers, and history from Bazarr
  doctor           Check library files and pending operations for lifecycle invariant violations (read-only)
  version          Print version, commit, build date, and Go runtime version

Run "telecine serve --help" for serve flags.
`)
}

func printVersion(w io.Writer) {
	_, _ = fmt.Fprintf(
		w,
		"telecine %s\ncommit: %s\nbuilt: %s\ngo: %s\n",
		version,
		commit,
		buildDate,
		runtime.Version(),
	)
}

func parseServeOptions(args []string, stderr io.Writer) (serveOptions, error) {
	var opts serveOptions
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&opts.configPath, "config", "", "Path to YAML or TOML config file")
	fs.StringVar(&opts.host, "host", "", "HTTP listen host override")
	fs.IntVar(&opts.port, "port", 0, "HTTP listen port override")
	fs.StringVar(&opts.dataDir, "data-dir", "", "Data directory override")

	if err := fs.Parse(args); err != nil {
		return serveOptions{}, err
	}
	if fs.NArg() > 0 {
		return serveOptions{}, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "config":
			opts.configSet = true
		case "host":
			opts.hostSet = true
		case "port":
			opts.portSet = true
		case "data-dir":
			opts.dataDirSet = true
		}
	})
	return opts, nil
}

func resolveConfigPath(opts serveOptions, lookupEnv func(string) (string, bool)) string {
	if trimmed := strings.TrimSpace(opts.configPath); opts.configSet && trimmed != "" {
		return trimmed
	}
	if lookupEnv != nil {
		if envCfg, ok := lookupEnv("TELECINE_CONFIG"); ok && strings.TrimSpace(envCfg) != "" {
			return strings.TrimSpace(envCfg)
		}
	}

	dataDir := config.Default().DataDir
	if opts.dataDirSet && strings.TrimSpace(opts.dataDir) != "" {
		dataDir = strings.TrimSpace(opts.dataDir)
	} else if lookupEnv != nil {
		if envDir, ok := lookupEnv("TELECINE_DATA_DIR"); ok && strings.TrimSpace(envDir) != "" {
			dataDir = strings.TrimSpace(envDir)
		}
	}
	return filepath.Join(dataDir, "config.yaml")
}

func loadAndOverrideConfig(opts serveOptions, lookupEnv func(string) (string, bool)) (config.Config, string, error) {
	return loadAndOverrideConfigWithInit(opts, lookupEnv, config.InitOverrides{}, false)
}

func loadAndOverrideConfigWithInit(opts serveOptions, lookupEnv func(string) (string, bool), init config.InitOverrides, readOnly bool) (config.Config, string, error) {
	configPath := resolveConfigPath(opts, lookupEnv)
	load := config.LoadWithEnvAndInit
	if readOnly {
		load = config.ReadWithEnv
	}
	cfg, err := load(configPath, lookupEnv, init)
	if err != nil {
		return config.Config{}, "", err
	}

	prevDefaultDB := filepath.Join(cfg.DataDir, "telecine.db")
	if opts.dataDirSet {
		cfg.DataDir = strings.TrimSpace(opts.dataDir)
		if cfg.DBPath == "" || cfg.DBPath == prevDefaultDB {
			cfg.DBPath = filepath.Join(cfg.DataDir, "telecine.db")
		}
	}
	if opts.hostSet {
		cfg.Host = strings.TrimSpace(opts.host)
	}
	if opts.portSet {
		cfg.Port = opts.port
	}

	if !readOnly {
		if err := cfg.Validate(); err != nil {
			return config.Config{}, "", err
		}
	}
	return cfg, configPath, nil
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func newLogger(w io.Writer, levelStr string, redactor *config.Redactor) *slog.Logger {
	base := slog.NewTextHandler(w, &slog.HandlerOptions{
		Level: parseLogLevel(levelStr),
	})
	return slog.New(config.NewRedactingHandler(base, redactor))
}

func seedDefaults(ctx context.Context, st *store.Store) error {
	if err := seedQualityDefinitions(ctx, st); err != nil {
		return err
	}
	return seedDefaultQualityProfile(ctx, st)
}

func seedQualityDefinitions(ctx context.Context, st *store.Store) error {
	existing, err := st.ReadQueries().ListQualityDefinitions(ctx)
	if err != nil {
		return fmt.Errorf("list quality definitions: %w", err)
	}
	if len(existing) > 0 {
		return nil
	}

	defaults := domain.DefaultQualityDefinitions()
	return st.WithTx(ctx, func(q *sqlc.Queries) error {
		for _, d := range defaults {
			var maxNull, prefNull sql.NullFloat64
			if d.MaxSize != nil {
				maxNull = sql.NullFloat64{Float64: *d.MaxSize, Valid: true}
			}
			if d.PreferredSize != nil {
				prefNull = sql.NullFloat64{Float64: *d.PreferredSize, Valid: true}
			}
			if _, uerr := q.UpsertQualityDefinition(ctx, sqlc.UpsertQualityDefinitionParams{
				QualityID:     int64(d.Quality.ID),
				Title:         d.Title,
				GroupName:     d.GroupName,
				Weight:        int64(d.Weight),
				MinSize:       d.MinSize,
				MaxSize:       maxNull,
				PreferredSize: prefNull,
			}); uerr != nil {
				return fmt.Errorf("seed quality definition %d: %w", d.Quality.ID, uerr)
			}
		}
		return nil
	})
}

func seedDefaultQualityProfile(ctx context.Context, st *store.Store) error {
	var missing []domain.MediaType
	for _, mt := range []domain.MediaType{domain.MediaTypeMovie, domain.MediaTypeSeries} {
		existing, err := st.ReadQueries().ListQualityProfilesByMediaType(ctx, string(mt))
		if err != nil {
			return fmt.Errorf("list %s quality profiles: %w", mt, err)
		}
		if len(existing) == 0 {
			missing = append(missing, mt)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	allowed1080p := map[int]bool{
		domain.QualityHDTV1080p.ID:   true,
		domain.QualityWEBDL1080p.ID:  true,
		domain.QualityWEBRip1080p.ID: true,
		domain.QualityBluray1080p.ID: true,
	}
	defs := domain.DefaultQualityDefinitions()
	items := make([]domain.QualityProfileItem, 0, len(defs))
	for _, d := range defs {
		q := d.Quality
		items = append(items, domain.QualityProfileItem{
			Quality: &q,
			Allowed: allowed1080p[q.ID],
		})
	}
	itemsJSON, err := json.Marshal(items)
	if err != nil {
		return fmt.Errorf("marshal default quality profile items: %w", err)
	}

	for _, mt := range missing {
		if _, err := st.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
			Name:                  "HD-1080p",
			MediaType:             string(mt),
			UpgradeAllowed:        1,
			Cutoff:                int64(domain.QualityBluray1080p.ID),
			ItemsJson:             string(itemsJSON),
			MinFormatScore:        0,
			CutoffFormatScore:     0,
			MinUpgradeFormatScore: 1,
			FormatItemsJson:       "[]",
			LanguageID:            int64(domain.LanguageOriginal.ID),
		}); err != nil {
			return fmt.Errorf("seed default %s quality profile: %w", mt, err)
		}
	}
	return nil
}

func loadQualityDefinitionsMap(ctx context.Context, st *store.Store) (map[int]domain.QualityDefinition, error) {
	rows, err := st.ReadQueries().ListQualityDefinitions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list quality definitions: %w", err)
	}
	out := make(map[int]domain.QualityDefinition, len(rows))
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
		out[q.ID] = domain.QualityDefinition{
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

func loadNamingConfig(ctx context.Context, st *store.Store) (organizer.NamingConfig, error) {
	naming := organizer.DefaultNamingConfig()
	row, err := st.ReadQueries().GetSetting(ctx, "naming")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return naming, nil
		}
		return naming, fmt.Errorf("get naming setting: %w", err)
	}
	if strings.TrimSpace(row.ValueJson) != "" {
		if err := json.Unmarshal([]byte(row.ValueJson), &naming); err != nil {
			return naming, fmt.Errorf("unmarshal naming setting: %w", err)
		}
	}
	return naming, nil
}

func newMetadataProvider(
	cfg config.Config,
	st *store.Store,
	redactor *config.Redactor,
	lookupEnv func(string) (string, bool),
) (metadata.Provider, error) {
	var upstream metadata.Provider
	if lookupEnv != nil {
		if proxyURL, ok := lookupEnv("TELECINE_RADARR_PROXY_URL"); ok && strings.TrimSpace(proxyURL) != "" {
			proxy, err := metadata.NewRadarrProxyProvider(metadata.RadarrProxyConfig{
				Enabled:  true,
				BaseURL:  strings.TrimSpace(proxyURL),
				Redactor: redactor,
			})
			if err != nil {
				return nil, fmt.Errorf("configure radarr metadata proxy: %w", err)
			}
			upstream = proxy
		}
	}
	if upstream == nil {
		if strings.TrimSpace(cfg.TMDBAPIKey) != "" {
			upstream = metadata.NewTMDBClient(metadata.TMDBConfig{
				BaseURL:  cfg.TMDBBaseURL,
				APIKey:   cfg.TMDBAPIKey,
				Redactor: redactor,
			})
		} else {
			proxy, err := metadata.NewRadarrProxyProvider(metadata.RadarrProxyConfig{
				Enabled:  true,
				BaseURL:  metadata.DefaultRadarrProxyBaseURL,
				Redactor: redactor,
			})
			if err != nil {
				return nil, fmt.Errorf("configure default radarr metadata proxy: %w", err)
			}
			upstream = proxy
		}
	}
	return metadata.NewCachedProvider(upstream, st), nil
}

// recoverAtStartup runs serving's startup recovery and logs what it did.
func recoverAtStartup(ctx context.Context, dataDir string, imp *importer.Importer, logger *slog.Logger) error {
	r, err := importer.RecoverAtStartup(ctx, imp, dataDir)
	for _, p := range r.Problems {
		msg := "kept a file during file journal recovery"
		if p.Retry {
			msg = "file journal recovery will retry an operation"
		}
		logger.Warn(msg, slog.String("path", p.Path), slog.String("reason", p.Reason))
	}
	// The settings recovery could not read are reported even when it
	// fails: the fatal error does not carry them.
	if r.RootsErr != nil {
		logger.Warn("failed to list root folders for startup recovery", slog.Any("error", r.RootsErr))
	}
	if r.RecycleBinErr != nil {
		logger.Warn("failed to read the recycle bin setting for startup recovery", slog.Any("error", r.RecycleBinErr))
	}
	if err != nil {
		return fmt.Errorf("startup recovery: %w", err)
	}
	if r.RolledBack+r.RolledForward > 0 {
		logger.Info("recovered interrupted file operations",
			slog.Int("rolled_back", r.RolledBack), slog.Int("rolled_forward", r.RolledForward))
	}
	if r.TempCleanupErr != nil {
		logger.Warn("failed to clean stale temp files", slog.Any("error", r.TempCleanupErr))
	}
	if len(r.RemovedTemp) > 0 {
		logger.Info("cleaned stale temp files", slog.Int("count", len(r.RemovedTemp)))
	}
	return nil
}

func loadTVNamingConfig(ctx context.Context, st *store.Store) (domain.TVNamingConfig, error) {
	naming := domain.DefaultTVNamingConfig()
	row, err := st.ReadQueries().GetSetting(ctx, "tv_naming")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return naming, nil
		}
		return naming, fmt.Errorf("get tv_naming setting: %w", err)
	}
	if strings.TrimSpace(row.ValueJson) != "" {
		if err := json.Unmarshal([]byte(row.ValueJson), &naming); err != nil {
			return naming, fmt.Errorf("unmarshal tv_naming setting: %w", err)
		}
	}
	return naming, nil
}

func newTVMetadataProvider(
	cfg config.Config,
	st *store.Store,
	redactor *config.Redactor,
) metadata.TVProvider {
	var upstream metadata.TVProvider = metadata.NewSkyHookClient(metadata.SkyHookConfig{
		BaseURL:  cfg.SkyHookBaseURL,
		Redactor: redactor,
	})
	if strings.TrimSpace(cfg.TMDBAPIKey) != "" {
		tmdbTV := metadata.NewTMDBTVClient(metadata.TMDBConfig{
			BaseURL:  cfg.TMDBBaseURL,
			APIKey:   cfg.TMDBAPIKey,
			Redactor: redactor,
		})
		upstream = metadata.NewFallbackTVProvider(upstream, tmdbTV)
	}
	return metadata.NewCachedTVProvider(upstream, st)
}

type tvCommandAdapter struct {
	svc    *scheduler.Service
	runner *scheduler.CommandRunner
	sched  *scheduler.Scheduler
}

var sonarrToSchedulerCommands = map[string]string{
	"seriessearch":              scheduler.CommandSeriesSearch,
	"seasonsearch":              scheduler.CommandSeasonSearch,
	"episodesearch":             scheduler.CommandEpisodeSearch,
	"missingepisodesearch":      scheduler.CommandMissingEpisodeSearch,
	"refreshseries":             scheduler.CommandRefreshSeries,
	"rescanseries":              scheduler.CommandRescanSeries,
	"renamefiles":               scheduler.CommandRenameSeries,
	"renameseries":              scheduler.CommandRenameSeries,
	"downloadedepisodesscan":    scheduler.CommandDownloadedEpisodesScan,
	"rsssync":                   scheduler.CommandRssSync,
	"refreshmonitoreddownloads": scheduler.CommandRefreshMonitoredDownloads,
	"housekeeping":              scheduler.CommandHousekeeping,
}

func (a *tvCommandAdapter) EnqueueCommand(ctx context.Context, name string, body map[string]any) (sonarr.CommandResource, error) {
	canonical, ok := sonarrToSchedulerCommands[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return sonarr.CommandResource{}, fmt.Errorf("%w: %s", sonarr.ErrUnknownCommand, name)
	}
	var payload any
	switch canonical {
	case scheduler.CommandRssSync, scheduler.CommandRefreshMonitoredDownloads, scheduler.CommandHousekeeping:
		payload = nil
	default:
		payload = body
	}
	cmd, err := a.runner.Enqueue(ctx, scheduler.EnqueueCommandRequest{
		Name:    canonical,
		Body:    payload,
		Trigger: domain.CommandTriggerManual,
	})
	if err != nil {
		if errors.Is(err, scheduler.ErrUnknownCommand) {
			return sonarr.CommandResource{}, fmt.Errorf("%w: %s", sonarr.ErrUnknownCommand, name)
		}
		if errors.Is(err, scheduler.ErrCommandConflict) {
			return sonarr.CommandResource{}, sonarrConflictError{err: err}
		}
		return sonarr.CommandResource{}, err
	}
	return schedulerCommandToSonarrResource(cmd), nil
}

type sonarrConflictError struct {
	err error
}

func (e sonarrConflictError) Error() string { return e.err.Error() }

func (e sonarrConflictError) Unwrap() error { return e.err }

func (e sonarrConflictError) Is(target error) bool {
	return target == sonarr.ErrCommandConflict
}

func (a *tvCommandAdapter) ListCommands(ctx context.Context) ([]sonarr.CommandResource, error) {
	cmds, err := a.runner.ListCommands(ctx, 100, 0)
	if err != nil {
		return nil, err
	}
	out := make([]sonarr.CommandResource, 0, len(cmds))
	for _, cmd := range cmds {
		out = append(out, schedulerCommandToSonarrResource(cmd))
	}
	return out, nil
}

func (a *tvCommandAdapter) GetCommand(ctx context.Context, id int64) (sonarr.CommandResource, error) {
	cmd, err := a.runner.GetCommand(ctx, id)
	if err != nil {
		if errors.Is(err, scheduler.ErrCommandNotFound) {
			return sonarr.CommandResource{}, sonarr.ErrCommandNotFound
		}
		return sonarr.CommandResource{}, err
	}
	return schedulerCommandToSonarrResource(cmd), nil
}

func (a *tvCommandAdapter) AbortCommand(ctx context.Context, id int64) error {
	_, err := a.runner.AbortCommand(ctx, id)
	if errors.Is(err, scheduler.ErrCommandNotFound) {
		return sonarr.ErrCommandNotFound
	}
	return err
}

func (a *tvCommandAdapter) ListTasks(_ context.Context) []sonarr.TaskResource {
	if a.sched == nil {
		return []sonarr.TaskResource{}
	}
	tasks := a.sched.ListTasks()
	out := make([]sonarr.TaskResource, 0, len(tasks))
	for _, t := range tasks {
		var dur time.Duration
		if t.LastStartTime != nil && t.LastExecution != nil {
			dur = t.LastExecution.Sub(*t.LastStartTime)
		}
		out = append(out, sonarr.TaskResource{
			ID:            t.ID,
			Name:          t.Name,
			TaskName:      t.TaskName,
			Interval:      int(t.Interval / time.Minute),
			LastExecution: formatUTCPtr(t.LastExecution),
			LastStartTime: formatUTCPtr(t.LastStartTime),
			NextExecution: t.NextExecution.UTC().Format("2006-01-02T15:04:05Z"),
			LastDuration:  formatDurationSpan(dur),
		})
	}
	return out
}

func (a *tvCommandAdapter) ListQueue(ctx context.Context) ([]sonarr.QueueEntry, error) {
	a.svc.RefreshActiveDownloadsIfStale(ctx, 3*time.Second)
	items := a.svc.ListTVQueue()
	now := time.Now().UTC()
	out := make([]sonarr.QueueEntry, 0, len(items))
	for _, item := range items {
		var added *time.Time
		if !item.AddedAt.IsZero() {
			t := item.AddedAt.UTC()
			added = &t
		}
		var serPtr *int64
		if item.SeriesID > 0 {
			sid := item.SeriesID
			serPtr = &sid
		}
		var epPtr *int64
		if len(item.EpisodeIDs) > 0 {
			eid := item.EpisodeIDs[0]
			epPtr = &eid
		}
		var timeLeft *time.Duration
		var estCompletion *time.Time
		if item.TimeLeft != nil && *item.TimeLeft > 0 {
			tl := *item.TimeLeft
			timeLeft = &tl
			est := now.Add(tl).UTC()
			estCompletion = &est
		}
		out = append(out, sonarr.QueueEntry{
			ID:                  item.QueueID,
			DownloadClientID:    item.DownloadClientID,
			Title:               item.Title,
			Protocol:            item.Protocol,
			Indexer:             item.Indexer,
			OutputPath:          item.OutputPath,
			Size:                item.Size,
			SizeLeft:            item.SizeLeft,
			TimeLeft:            timeLeft,
			EstimatedCompletion: estCompletion,
			Added:               added,
			State:               item.State,
			Status:              item.Status,
			ClientStatus:        item.ClientStatus,
			ClientStatusDetail:  item.ClientStatusDetail,
			StatusMessages:      item.StatusMessages,
			DownloadID:          item.ID,
			SeriesID:            serPtr,
			EpisodeID:           epPtr,
			SeasonNumber:        item.SeasonNumber,
			Quality:             item.Quality,
		})
	}
	return out, nil
}

func (a *tvCommandAdapter) RemoveQueueItem(ctx context.Context, id int64, removeFromClient, blocklist bool) error {
	err := a.svc.RemoveTVQueueItem(ctx, id, removeFromClient, blocklist, false)
	if errors.Is(err, scheduler.ErrTrackedDownloadNotFound) {
		return sonarr.ErrQueueItemNotFound
	}
	return err
}

func schedulerCommandToSonarrResource(cmd domain.Command) sonarr.CommandResource {
	priority := "normal"
	if cmd.Priority > 0 {
		priority = "high"
	} else if cmd.Priority < 0 {
		priority = "low"
	}
	status := string(cmd.Status)
	if !cmd.Status.Valid() {
		status = string(domain.CommandStatusQueued)
	}
	result := "unknown"
	switch cmd.Status {
	case domain.CommandStatusCompleted:
		result = "successful"
	case domain.CommandStatusFailed, domain.CommandStatusAborted:
		result = "unsuccessful"
	}
	trigger := string(cmd.Trigger)
	if trigger == "" {
		trigger = string(domain.CommandTriggerManual)
	}
	queued := cmd.QueuedAt.UTC().Format("2006-01-02T15:04:05Z")
	started := formatUTCPtrString(cmd.StartedAt)
	ended := formatUTCPtrString(cmd.EndedAt)
	var duration *string
	if cmd.StartedAt != nil && cmd.EndedAt != nil {
		d := formatDurationSpan(cmd.EndedAt.Sub(*cmd.StartedAt))
		duration = &d
	}
	stateChange := &queued
	if ended != nil {
		stateChange = ended
	} else if started != nil {
		stateChange = started
	}
	var completionMsg *string
	if cmd.Message != "" {
		m := cmd.Message
		completionMsg = &m
	}
	return sonarr.CommandResource{
		ID:          cmd.ID,
		Name:        cmd.Name,
		CommandName: cmd.Name,
		Message:     cmd.Message,
		Body: &sonarr.CommandBodyResource{
			SendUpdatesToClient: true,
			UpdateScheduledTask: true,
			CompletionMessage:   completionMsg,
			Name:                cmd.Name,
			LastExecutionTime:   ended,
			LastStartTime:       started,
			Trigger:             trigger,
		},
		Priority:            priority,
		Status:              status,
		Result:              result,
		Queued:              queued,
		Started:             started,
		Ended:               ended,
		Duration:            duration,
		Exception:           cmd.Exception,
		Trigger:             trigger,
		StateChangeTime:     stateChange,
		SendUpdatesToClient: true,
		UpdateScheduledTask: true,
		LastExecutionTime:   ended,
	}
}

func formatUTCPtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05Z")
}

func formatUTCPtrString(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.UTC().Format("2006-01-02T15:04:05Z")
	return &s
}

func formatDurationSpan(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalSecs := int64(d.Seconds())
	hours := totalSecs / 3600
	mins := (totalSecs % 3600) / 60
	secs := totalSecs % 60
	return fmt.Sprintf("%02d:%02d:%02d", hours, mins, secs)
}

type httpListenerBinding struct {
	server   *http.Server
	listener net.Listener
}

func buildUnifiedHTTPMux(
	radarrSrv *v3.Server,
	sonarrSrv *sonarr.Server,
	prowlarrSrv *prowlarr.Server,
) http.Handler {
	radarrPrefixedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		p := strings.TrimPrefix(r2.URL.Path, "/radarr")
		if p == "" {
			p = "/"
		}
		r2.URL.Path = p
		r2.URL.RawPath = ""
		radarrSrv.ServeHTTP(w, r2)
	})

	rootMux := http.NewServeMux()
	rootMux.Handle("/sonarr", sonarrSrv)
	rootMux.Handle("/sonarr/", sonarrSrv)
	rootMux.Handle("/prowlarr", prowlarrSrv)
	rootMux.Handle("/prowlarr/", prowlarrSrv)
	rootMux.Handle("/radarr", radarrPrefixedHandler)
	rootMux.Handle("/radarr/", radarrPrefixedHandler)
	rootMux.Handle("/", radarrSrv)
	return rootMux
}

func runServe(
	ctx context.Context,
	opts serveOptions,
	logOut io.Writer,
	lookupEnv func(string) (string, bool),
) error {
	resolved, _, err := loadAndOverrideConfigWithInit(opts, lookupEnv, config.InitOverrides{}, true)
	if err != nil {
		return err
	}

	dbPath := resolved.DBPath
	serveLock, err := lockServingDatabase(dbPath)
	if err != nil {
		return fmt.Errorf("acquire serving lock: %w", err)
	}
	defer func() { _ = serveLock.Close() }()

	// A previous server may have replaced the config just before releasing the lock.
	cfg, configPath, err := loadAndOverrideConfig(opts, lookupEnv)
	if err != nil {
		return err
	}
	if cfg.DBPath != dbPath {
		return errors.New("database path changed during startup; retry serving")
	}
	redactor := config.NewRedactor(cfg.Secrets()...)
	logger := newLogger(logOut, cfg.LogLevel, redactor)

	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			logger.Error("failed to close store", slog.Any("error", cerr))
		}
	}()

	if err := seedDefaults(ctx, st); err != nil {
		return fmt.Errorf("seed defaults: %w", err)
	}

	naming, err := loadNamingConfig(ctx, st)
	if err != nil {
		return err
	}
	tvNaming, err := loadTVNamingConfig(ctx, st)
	if err != nil {
		return err
	}
	qDefsMap, err := loadQualityDefinitionsMap(ctx, st)
	if err != nil {
		return err
	}

	metaProvider, err := newMetadataProvider(cfg, st, redactor, lookupEnv)
	if err != nil {
		return err
	}
	tvMeta := newTVMetadataProvider(cfg, st, redactor)

	builder := organizer.NewBuilder(naming, organizer.Options{
		QualityDefinitions: qDefsMap,
	})

	libSvc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Provider:  metaProvider,
		Organizer: builder,
	})
	if err != nil {
		return fmt.Errorf("init library service: %w", err)
	}

	seriesSvc := library.NewSeriesService(st, tvMeta, library.WithTVNamingConfig(tvNaming))
	statsRec := indexer.NewStoreStatsRecorder(st, indexer.WithStatsRedactor(redactor))
	backoff := indexer.NewBackoffTracker()
	indexerHub := indexer.NewHub(
		indexer.WithHubBackoff(backoff),
		indexer.WithHubStats(statsRec),
		indexer.WithHubRedactor(redactor),
	)
	episodeEngine := decision.NewEpisodeEngine()

	prober := mediainfo.NewFFProbe(mediainfo.WithBinary(cfg.FFprobePath))

	impCfg := importer.DefaultConfig()
	impCfg.NamingConfig = naming
	imp := importer.New(st, prober, builder, impCfg)

	if err := recoverAtStartup(ctx, cfg.DataDir, imp, logger); err != nil {
		return err
	}

	bus := scheduler.NewEventBus()
	defer bus.Close()

	subSvc := subtitle.NewService(st, nil, logger, func(eventType string, payload any) {
		bus.Publish(scheduler.Event{
			Type:      scheduler.EventType(eventType),
			Action:    scheduler.EventActionUpdated,
			Resource:  payload,
			Timestamp: time.Now().UTC(),
		})
	})
	if err := subSvc.SeedDefaults(ctx); err != nil {
		return fmt.Errorf("seed subtitle defaults: %w", err)
	}

	svc, err := scheduler.NewService(
		scheduler.ServiceConfig{
			Store:          st,
			Library:        libSvc,
			Metadata:       metaProvider,
			Prober:         prober,
			Backoff:        backoff,
			EventBus:       bus,
			ApplicationURL: cfg.ApplicationURL,
		},
		scheduler.WithSeriesService(seriesSvc),
		scheduler.WithTVMetadata(tvMeta),
		scheduler.WithEpisodeEngine(episodeEngine),
		scheduler.WithIndexerHub(indexerHub),
		scheduler.WithStatsRecorder(statsRec),
		scheduler.WithOnMovieImported(func(subCtx context.Context, movieID int64) {
			settings, sErr := subSvc.GetSettings(subCtx)
			if sErr != nil || !settings.AutoSearchOnImport {
				return
			}
			if _, aErr := subSvc.AutoSearchMovie(subCtx, movieID); aErr != nil {
				logger.Warn("auto subtitle search after movie import failed", slog.Int64("movieId", movieID), slog.Any("error", aErr))
			}
		}),
		scheduler.WithOnEpisodesImported(func(subCtx context.Context, episodeIDs []int64) {
			settings, sErr := subSvc.GetSettings(subCtx)
			if sErr != nil || !settings.AutoSearchOnImport {
				return
			}
			for _, epID := range episodeIDs {
				if _, aErr := subSvc.AutoSearchEpisode(subCtx, epID); aErr != nil {
					logger.Warn("auto subtitle search after episode import failed", slog.Int64("episodeId", epID), slog.Any("error", aErr))
				}
			}
		}),
		scheduler.WithSubtitleSearcher(func(subCtx context.Context) (string, error) {
			sum, sErr := subSvc.ScanWantedAndDownload(subCtx)
			if sErr != nil {
				return "", sErr
			}
			return fmt.Sprintf("Subtitle search scanned %d item(s), downloaded %d subtitle(s)", sum.Scanned, sum.Downloaded), nil
		}),
	)
	if err != nil {
		return fmt.Errorf("init scheduler service: %w", err)
	}

	runner := scheduler.NewCommandRunner(st, bus)
	runner.RegisterServiceHandlers(svc)
	sched := scheduler.NewScheduler(runner, scheduler.DefaultScheduleConfig())

	srv, err := v3.NewServer(v3.ServerConfig{
		Config:        &cfg,
		ConfigPath:    configPath,
		Store:         st,
		Library:       libSvc,
		Metadata:      metaProvider,
		Service:       svc,
		CommandRunner: runner,
		Scheduler:     sched,
		EventBus:      bus,
		Organizer:     builder,
		Prober:        prober,
		Subtitles:     subSvc,
		Redactor:      redactor,
		Logger:        logger,
		Version:       version,
		UIHandler:     webui.Handler(),
	})
	if err != nil {
		return fmt.Errorf("init api server: %w", err)
	}

	tvAdapter := &tvCommandAdapter{
		svc:    svc,
		runner: runner,
		sched:  sched,
	}
	newSonarrServer := func(urlBase string) (*sonarr.Server, error) {
		sonarrCfg := cfg
		sonarrCfg.URLBase = urlBase
		return sonarr.NewServer(sonarr.ServerConfig{
			Config:           &sonarrCfg,
			URLBase:          urlBase,
			APIKeyFunc:       srv.CurrentAPIKey,
			HostCredentials:  srv,
			SessionValidator: srv.ValidateBrowserSession,
			Store:            st,
			Series:           seriesSvc,
			TVMetadata:       tvMeta,
			Importer:         imp,
			Prober:           prober,
			CommandExecutor:  tvAdapter,
			ReleaseGrabber: func(ctx context.Context, series domain.Series, episodes []domain.Episode, release domain.ReleaseInfo) error {
				_, gerr := svc.GrabEpisodeRelease(ctx, series, episodes, release)
				return gerr
			},
			StatsRecorder: statsRec,
			Redactor:      redactor,
			Logger:        logger,
		})
	}

	sonarrSrv, err := newSonarrServer("/sonarr")
	if err != nil {
		return fmt.Errorf("init sonarr api server: %w", err)
	}

	prowlarrSrv, err := prowlarr.NewServer(prowlarr.ServerConfig{
		Store:            st,
		APIKeyFunc:       srv.CurrentAPIKey,
		SessionValidator: srv.ValidateBrowserSession,
		URLBase:          "/prowlarr",
		Logger:           logger,
		Redactor:         redactor,
		Hub:              indexerHub,
		StatsRecorder:    statsRec,
		DownloadClientFactory: func(c domain.DownloadClientConfig) (download.Client, error) {
			return download.NewClient(c)
		},
	})
	if err != nil {
		return fmt.Errorf("init prowlarr api server: %w", err)
	}

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}

	bindings := []httpListenerBinding{
		{
			server: &http.Server{
				Addr:              addr,
				Handler:           buildUnifiedHTTPMux(srv, sonarrSrv, prowlarrSrv),
				ReadHeaderTimeout: 10 * time.Second,
			},
			listener: ln,
		},
	}

	var sonarrAddr string
	if cfg.SonarrPort > 0 {
		sonarrPortSrv, serr := newSonarrServer("")
		if serr != nil {
			_ = ln.Close()
			return fmt.Errorf("init sonarr port server: %w", serr)
		}
		sonarrAddr = net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.SonarrPort))
		sonarrLn, lerr := (&net.ListenConfig{}).Listen(ctx, "tcp", sonarrAddr)
		if lerr != nil {
			_ = ln.Close()
			return fmt.Errorf("listen sonarr port %s: %w", sonarrAddr, lerr)
		}
		bindings = append(bindings, httpListenerBinding{
			server: &http.Server{
				Addr:              sonarrAddr,
				Handler:           sonarrPortSrv.Handler(),
				ReadHeaderTimeout: 10 * time.Second,
			},
			listener: sonarrLn,
		})
	}

	if err := sched.Start(ctx); err != nil {
		for _, b := range bindings {
			_ = b.listener.Close()
		}
		return fmt.Errorf("start scheduler: %w", err)
	}
	defer svc.Stop()
	defer sched.Stop()

	errCh := make(chan error, len(bindings))
	for _, b := range bindings {
		binding := b
		go func() {
			errCh <- binding.server.Serve(binding.listener)
		}()
	}

	logAttrs := []any{
		slog.String("address", ln.Addr().String()),
		slog.String("version", version),
		slog.String("config", configPath),
		slog.String("data_dir", cfg.DataDir),
		slog.String("db_path", cfg.DBPath),
	}
	if len(bindings) > 1 {
		logAttrs = append(logAttrs, slog.String("sonarr_address", bindings[1].listener.Addr().String()))
	}
	logger.Info("telecine server started", logAttrs...)

	shutdownAll := func() error {
		bus.Close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
		defer cancel()

		var firstErr error
		for _, b := range bindings {
			if sErr := b.server.Shutdown(shutdownCtx); sErr != nil && firstErr == nil {
				firstErr = sErr
			}
		}
		sched.Stop()
		svc.Stop()
		return firstErr
	}

	remaining := len(bindings)
	for remaining > 0 {
		select {
		case serveErr := <-errCh:
			remaining--
			if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				_ = shutdownAll()
				for remaining > 0 {
					if drainErr := <-errCh; drainErr != nil && !errors.Is(drainErr, http.ErrServerClosed) {
						logger.Warn("http server shutdown error", slog.Any("error", drainErr))
					}
					remaining--
				}
				return fmt.Errorf("http server: %w", serveErr)
			}

		case <-ctx.Done():
			logger.Info("shutting down telecine server")
			shutdownErr := shutdownAll()
			for remaining > 0 {
				serveErr := <-errCh
				remaining--
				if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && shutdownErr == nil {
					shutdownErr = serveErr
				}
			}
			if shutdownErr != nil {
				return fmt.Errorf("shutdown http server: %w", shutdownErr)
			}
			return nil
		}
	}
	return nil
}
