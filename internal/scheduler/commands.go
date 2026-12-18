package scheduler

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const (
	CommandMoviesSearch              = "MoviesSearch"
	CommandRefreshMovie              = "RefreshMovie"
	CommandRescanMovie               = "RescanMovie"
	CommandRssSync                   = "RssSync"
	CommandRenameFiles               = "RenameFiles"
	CommandRenameMovie               = "RenameMovie"
	CommandDownloadedMoviesScan      = "DownloadedMoviesScan"
	CommandRefreshMonitoredDownloads = "RefreshMonitoredDownloads"
	CommandHousekeeping              = "Housekeeping"
	CommandSeriesSearch              = "SeriesSearch"
	CommandSeasonSearch              = "SeasonSearch"
	CommandEpisodeSearch             = "EpisodeSearch"
	CommandMissingEpisodeSearch      = "MissingEpisodeSearch"
	CommandRefreshSeries             = "RefreshSeries"
	CommandRescanSeries              = "RescanSeries"
	CommandRenameSeries              = "RenameSeries"
	CommandDownloadedEpisodesScan    = "DownloadedEpisodesScan"
	CommandSubtitleSearch            = "SubtitleSearch"
	defaultCommandRunnerWorkerCount  = 2
)

var (
	// ErrUnknownCommand indicates an unrecognized or unregistered command name.
	ErrUnknownCommand = errors.New("unknown command")
	// ErrCommandNotFound indicates the requested command ID does not exist.
	ErrCommandNotFound = errors.New("command not found")
	// ErrCommandConflict indicates an active command on the same target uses conflicting options.
	ErrCommandConflict = errors.New("conflicting active command")
)

// MoviesSearchBody is the JSON body for the MoviesSearch command.
type MoviesSearchBody struct {
	MovieIDs []int64 `json:"movieIds"`
}

// RefreshMovieBody is the JSON body for the RefreshMovie command.
type RefreshMovieBody struct {
	MovieID  int64   `json:"movieId,omitempty"`
	MovieIDs []int64 `json:"movieIds,omitempty"`
}

// RescanMovieBody is the JSON body for the RescanMovie command.
type RescanMovieBody struct {
	MovieID  int64   `json:"movieId,omitempty"`
	MovieIDs []int64 `json:"movieIds,omitempty"`
}

// RenameFilesBody is the JSON body for the RenameFiles command.
type RenameFilesBody struct {
	MovieID int64   `json:"movieId"`
	Files   []int64 `json:"files,omitempty"`
}

// RenameMovieBody is the JSON body for the RenameMovie command.
type RenameMovieBody struct {
	MovieIDs []int64 `json:"movieIds"`
}

// DownloadedMoviesScanBody is the JSON body for the DownloadedMoviesScan command.
type DownloadedMoviesScanBody struct {
	Path             string `json:"path,omitempty"`
	DownloadClientID int64  `json:"downloadClientId,omitempty"`
	ImportMode       string `json:"importMode,omitempty"`
}

// SeriesSearchBody is the JSON body for the SeriesSearch command.
type SeriesSearchBody struct {
	SeriesID  int64   `json:"seriesId,omitempty"`
	SeriesIDs []int64 `json:"seriesIds,omitempty"`
}

// SeasonSearchBody is the JSON body for the SeasonSearch command.
type SeasonSearchBody struct {
	SeriesID     int64 `json:"seriesId"`
	SeasonNumber int   `json:"seasonNumber"`
}

// EpisodeSearchBody is the JSON body for the EpisodeSearch command.
type EpisodeSearchBody struct {
	EpisodeIDs []int64 `json:"episodeIds"`
}

// MissingEpisodeSearchBody is the JSON body for the MissingEpisodeSearch command.
type MissingEpisodeSearchBody struct {
	SeriesID int64 `json:"seriesId,omitempty"`
}

// RefreshSeriesBody is the JSON body for the RefreshSeries command.
type RefreshSeriesBody struct {
	SeriesID  int64   `json:"seriesId,omitempty"`
	SeriesIDs []int64 `json:"seriesIds,omitempty"`
}

// RescanSeriesBody is the JSON body for the RescanSeries command.
type RescanSeriesBody struct {
	SeriesID  int64   `json:"seriesId,omitempty"`
	SeriesIDs []int64 `json:"seriesIds,omitempty"`
}

// RenameSeriesBody is the JSON body for the RenameSeries command.
type RenameSeriesBody struct {
	SeriesID  int64   `json:"seriesId,omitempty"`
	SeriesIDs []int64 `json:"seriesIds,omitempty"`
	Files     []int64 `json:"files,omitempty"`
}

// DownloadedEpisodesScanBody is the JSON body for the DownloadedEpisodesScan command.
type DownloadedEpisodesScanBody struct {
	Path             string `json:"path,omitempty"`
	DownloadClientID int64  `json:"downloadClientId,omitempty"`
	ImportMode       string `json:"importMode,omitempty"`
}

// EnqueueCommandRequest describes a command submission to CommandRunner.
type EnqueueCommandRequest struct {
	Name             string
	Body             any
	BodyJSON         string
	Priority         int
	Trigger          domain.CommandTrigger
	DeduplicationKey string
}

// CommandHandler executes an asynchronous command and returns a completion message.
type CommandHandler func(ctx context.Context, cmd domain.Command) (string, error)

type activeCommand struct {
	ctx        context.Context
	cancel     context.CancelFunc
	aborted    atomic.Bool
	rolledBack atomic.Bool
	done       chan struct{}
}

// CommandRunnerOption configures a CommandRunner.
type CommandRunnerOption func(*CommandRunner)

// WithWorkerCount sets the number of concurrent worker goroutines executing commands.
func WithWorkerCount(n int) CommandRunnerOption {
	return func(r *CommandRunner) {
		if n > 0 {
			r.workerCount = n
		}
	}
}

// WithCommandClock overrides the clock used for command timestamps.
func WithCommandClock(now func() time.Time) CommandRunnerOption {
	return func(r *CommandRunner) {
		if now != nil {
			r.nowFn = now
		}
	}
}

// CommandRunner persists asynchronous commands in SQLite, deduplicates concurrent active
// commands, executes handlers across a worker pool, and supports per-command cancellation.
type CommandRunner struct {
	store       *store.Store
	bus         *EventBus
	workerCount int
	nowFn       func() time.Time

	handlersMu sync.RWMutex
	handlers   map[string]CommandHandler

	activeMu sync.Mutex
	active   map[int64]*activeCommand

	lifecycleMu sync.Mutex
	started     bool
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	wakeCh      chan struct{}

	scanTargetMu    sync.Mutex
	scanTargetReady atomic.Bool

	// Unexported test hooks for deterministic worker/claim boundary synchronization.
	onWorkerIdle           func(workerID int)
	onAfterClaim           func(cmdID int64)
	onBeforeClaimCommit    func(cmdID int64) error
	onBeforeScanIndexWrite func()
}

// NewCommandRunner constructs a CommandRunner backed by st and optional EventBus.
func NewCommandRunner(st *store.Store, bus *EventBus, opts ...CommandRunnerOption) *CommandRunner {
	r := &CommandRunner{
		store:       st,
		bus:         bus,
		workerCount: defaultCommandRunnerWorkerCount,
		nowFn:       func() time.Time { return time.Now().UTC() },
		handlers:    make(map[string]CommandHandler),
		active:      make(map[int64]*activeCommand),
		wakeCh:      make(chan struct{}, 1),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// RegisterHandler registers an execution handler for command name.
func (r *CommandRunner) RegisterHandler(name string, handler CommandHandler) {
	if strings.TrimSpace(name) == "" || handler == nil {
		return
	}
	r.handlersMu.Lock()
	defer r.handlersMu.Unlock()
	r.handlers[name] = handler
}

// RegisterServiceHandlers wires all standard Radarr/telecine commands to svc.
func (r *CommandRunner) RegisterServiceHandlers(svc *Service) {
	if svc == nil {
		return
	}
	r.RegisterHandler(CommandMoviesSearch, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body MoviesSearchBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		isUser := cmd.Trigger == domain.CommandTriggerManual
		grabbed, err := svc.SearchMovies(ctx, body.MovieIDs, isUser)
		if err != nil && grabbed > 0 {
			// A search goes on past a movie it could not check, so its
			// grabs may follow the error: the report names no order.
			return "", fmt.Errorf("grabbed %d release(s) while processing the search for %d movie(s); %w", grabbed, len(body.MovieIDs), err)
		}
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Searched %d movie(s), grabbed %d release(s)", len(body.MovieIDs), grabbed), nil
	})
	r.RegisterHandler(CommandRefreshMovie, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body RefreshMovieBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		ids := normalizeIDList(body.MovieID, body.MovieIDs)
		count, err := svc.RefreshMovies(ctx, ids)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Refreshed %d movie(s)", count), nil
	})
	r.RegisterHandler(CommandRescanMovie, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body RescanMovieBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		ids := normalizeIDList(body.MovieID, body.MovieIDs)
		count, err := svc.RescanMovies(ctx, ids)
		return rescanResult(count, "movie(s)", err)
	})
	r.RegisterHandler(CommandRssSync, func(ctx context.Context, _ domain.Command) (string, error) {
		res, err := svc.RssSync(ctx)
		if err != nil {
			return "", err
		}
		msg := fmt.Sprintf("RSS sync evaluated %d release(s), grabbed %d", res.ReleasesEvaluated, res.Grabbed)
		if len(res.GrabErrors) > 0 {
			// Such as a queue it could not read, without which nothing
			// was grabbed: not the same as nothing approved.
			msg += fmt.Sprintf("; %d error(s) during grab evaluation: %s", len(res.GrabErrors), strings.Join(res.GrabErrors, "; "))
		}
		return msg, nil
	})
	r.RegisterHandler(CommandRenameFiles, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body RenameFilesBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		renamed, err := svc.RenameFiles(ctx, body.MovieID, body.Files)
		if err != nil {
			return "", partialProgress(err, renamed, "Renamed %d file(s)")
		}
		return fmt.Sprintf("Renamed %d file(s)", renamed), nil
	})
	r.RegisterHandler(CommandRenameMovie, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body RenameMovieBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		renamed, err := svc.RenameMovies(ctx, body.MovieIDs)
		if err != nil {
			return "", partialProgress(err, renamed, "Renamed %d file(s)")
		}
		return fmt.Sprintf("Renamed %d file(s)", renamed), nil
	})
	r.RegisterHandler(CommandDownloadedMoviesScan, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body DownloadedMoviesScanBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		imported, err := svc.DownloadedMoviesScan(ctx, body.Path, body.DownloadClientID, body.ImportMode)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Downloaded movies scan imported %d item(s)", imported), nil
	})
	r.RegisterHandler(CommandRefreshMonitoredDownloads, func(ctx context.Context, _ domain.Command) (string, error) {
		res, err := svc.RefreshMonitoredDownloads(ctx)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Polled %d download(s), imported %d, failed %d", res.Polled, res.Imported, res.Failed), nil
	})
	r.RegisterHandler(CommandHousekeeping, func(ctx context.Context, _ domain.Command) (string, error) {
		res, err := svc.Housekeeping(ctx)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(
			"Housekeeping removed %d cache entries and %d old commands",
			res.ExpiredCacheDeleted,
			res.OldCommandsPruned,
		), nil
	})
	r.RegisterHandler(CommandSeriesSearch, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body SeriesSearchBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		ids := normalizeIDList(body.SeriesID, body.SeriesIDs)
		if len(ids) == 0 {
			return "", errors.New("seriesId is required")
		}
		isUser := cmd.Trigger == domain.CommandTriggerManual
		grabbed := 0
		for _, id := range ids {
			g, err := svc.SearchSeries(ctx, id, isUser)
			if err != nil {
				return "", err
			}
			grabbed += g
		}
		return fmt.Sprintf("Searched %d series, grabbed %d release(s)", len(ids), grabbed), nil
	})
	r.RegisterHandler(CommandSeasonSearch, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body SeasonSearchBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		if body.SeriesID <= 0 {
			return "", errors.New("seriesId is required")
		}
		isUser := cmd.Trigger == domain.CommandTriggerManual
		grabbed, err := svc.SearchSeason(ctx, body.SeriesID, body.SeasonNumber, isUser)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Searched series %d season %d, grabbed %d release(s)", body.SeriesID, body.SeasonNumber, grabbed), nil
	})
	r.RegisterHandler(CommandEpisodeSearch, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body EpisodeSearchBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		isUser := cmd.Trigger == domain.CommandTriggerManual
		grabbed, err := svc.SearchEpisodes(ctx, body.EpisodeIDs, isUser)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Searched %d episode(s), grabbed %d release(s)", len(body.EpisodeIDs), grabbed), nil
	})
	r.RegisterHandler(CommandMissingEpisodeSearch, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body MissingEpisodeSearchBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		isUser := cmd.Trigger == domain.CommandTriggerManual
		grabbed, err := svc.MissingEpisodeSearch(ctx, body.SeriesID, isUser)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Missing episode search grabbed %d release(s)", grabbed), nil
	})
	r.RegisterHandler(CommandRefreshSeries, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body RefreshSeriesBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		ids := normalizeIDList(body.SeriesID, body.SeriesIDs)
		count, err := svc.RefreshSeries(ctx, ids)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Refreshed %d series", count), nil
	})
	r.RegisterHandler(CommandRescanSeries, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body RescanSeriesBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		ids := normalizeIDList(body.SeriesID, body.SeriesIDs)
		count, err := svc.RescanSeries(ctx, ids)
		return rescanResult(count, "series", err)
	})
	r.RegisterHandler(CommandRenameSeries, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body RenameSeriesBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		ids := normalizeIDList(body.SeriesID, body.SeriesIDs)
		renamed, err := svc.RenameSeries(ctx, ids, body.Files)
		if err != nil {
			return "", partialProgress(err, renamed, "Renamed %d episode file(s)")
		}
		return fmt.Sprintf("Renamed %d episode file(s)", renamed), nil
	})
	r.RegisterHandler(CommandDownloadedEpisodesScan, func(ctx context.Context, cmd domain.Command) (string, error) {
		var body DownloadedEpisodesScanBody
		if err := decodeCommandBody(cmd.BodyJSON, &body); err != nil {
			return "", err
		}
		imported, err := svc.DownloadedEpisodesScan(ctx, body.Path, body.DownloadClientID, body.ImportMode)
		msg := fmt.Sprintf("Downloaded episodes scan imported %d item(s)", imported)
		var notices *ScanNotices
		if errors.As(err, &notices) && error(notices) == err {
			return msg + "; " + notices.Error(), nil
		}
		if err != nil {
			return "", err
		}
		return msg, nil
	})
	r.RegisterHandler(CommandSubtitleSearch, func(ctx context.Context, _ domain.Command) (string, error) {
		return svc.SearchWantedSubtitles(ctx)
	})
}

// Start reconciles any crashed started commands from prior runs and launches worker goroutines.
func (r *CommandRunner) Start(ctx context.Context) error {
	if r.store == nil {
		return errors.New("command runner requires store")
	}

	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.started {
		return nil
	}

	if err := r.reconcileInterruptedCommands(ctx); err != nil {
		return err
	}

	runCtx, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	r.started = true

	for workerID := range r.workerCount {
		r.wg.Add(1)
		go r.workerLoop(runCtx, workerID)
	}
	r.signalWake()
	return nil
}

// Stop cancels all active commands and waits for worker goroutines to exit cleanly.
func (r *CommandRunner) Stop() {
	r.lifecycleMu.Lock()
	if !r.started {
		r.lifecycleMu.Unlock()
		return
	}
	cancel := r.cancel
	r.started = false
	r.cancel = nil
	r.lifecycleMu.Unlock()

	if cancel != nil {
		cancel()
	}
	r.wg.Wait()
}

// Enqueue persists a command in SQLite, returning any existing active command sharing the
// same deduplication key instead of creating a duplicate.
func (r *CommandRunner) Enqueue(ctx context.Context, req EnqueueCommandRequest) (domain.Command, error) {
	if r.store == nil {
		return domain.Command{}, errors.New("command runner requires store")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return domain.Command{}, fmt.Errorf("%w: empty command name", ErrUnknownCommand)
	}
	if !r.hasHandler(name) {
		return domain.Command{}, fmt.Errorf("%w: %s", ErrUnknownCommand, name)
	}

	bodyJSON, err := resolveBodyJSON(req.Body, req.BodyJSON)
	if err != nil {
		return domain.Command{}, fmt.Errorf("encode command body: %w", err)
	}

	isScan, incomingPath, incomingTargetID, incomingClientID, incomingMode, serr := parseScanCommandTarget(name, bodyJSON)
	if serr != nil {
		return domain.Command{}, serr
	}

	dedupKey := strings.TrimSpace(req.DeduplicationKey)
	if dedupKey == "" {
		if isScan {
			dedupKey = formatScanDeduplicationKey(name, incomingPath, incomingClientID)
		} else {
			dedupKey, err = BuildDeduplicationKey(name, bodyJSON)
			if err != nil {
				return domain.Command{}, err
			}
		}
	}

	pathScan := isScan && incomingPath != ""
	if pathScan {
		if err := r.ensureScanTargetIndex(ctx); err != nil {
			return domain.Command{}, err
		}
	}

	trigger := req.Trigger
	if trigger == "" {
		trigger = domain.CommandTriggerManual
	}
	now := r.nowFn().UTC()

	var (
		out        domain.Command
		createdNew bool
	)
	var check func(activeScanCandidate) (bool, error)
	enqueue := func(tx *sql.Tx, q *sqlc.Queries) error {
		var existing sqlc.Command
		var lookupErr error
		if pathScan {
			// New or changed active rows must be checked without holding the writer.
			existing, lookupErr = findActiveScanCandidate(ctx, tx, dedupKey, name, incomingPath, incomingTargetID, check)
		} else {
			existing, lookupErr = q.GetActiveCommandByDedupKey(ctx, dedupKey)
		}
		if lookupErr == nil {
			out, lookupErr = commandFromSQLC(existing)
			return lookupErr
		}
		if !errors.Is(lookupErr, sql.ErrNoRows) {
			return fmt.Errorf("check active command deduplication: %w", lookupErr)
		}

		cmd := domain.NewCommand(name, bodyJSON, dedupKey, trigger, req.Priority, now)
		row, cerr := q.CreateCommand(ctx, sqlc.CreateCommandParams{
			Name:             cmd.Name,
			BodyJson:         cmd.BodyJSON,
			Priority:         int64(cmd.Priority),
			Status:           string(cmd.Status),
			TriggerSource:    string(cmd.Trigger),
			DeduplicationKey: cmd.DeduplicationKey,
			Message:          cmd.Message,
			Exception:        cmd.Exception,
			QueuedAt:         cmd.QueuedAt.UTC().Format(time.RFC3339Nano),
		})
		if cerr != nil {
			return fmt.Errorf("create command: %w", cerr)
		}
		if pathScan {
			if _, ierr := tx.ExecContext(
				ctx,
				`INSERT OR REPLACE INTO command_scan_targets (command_id, name, scan_target, scan_target_id) VALUES (?, ?, ?, ?)`,
				row.ID,
				cmd.Name,
				incomingPath,
				incomingTargetID,
			); ierr != nil {
				return fmt.Errorf("index scan command target: %w", ierr)
			}
		}
		conv, cerr := commandFromSQLC(row)
		if cerr != nil {
			return cerr
		}
		out = conv
		createdNew = true
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return domain.Command{}, err
		}
		if pathScan {
			type verdict struct {
				valid bool
				err   error
			}
			checked := make(map[activeScanCandidate]verdict)
			_, err := findActiveScanCandidate(ctx, r.store.ReaderDB(), dedupKey, name, incomingPath, incomingTargetID, func(c activeScanCandidate) (bool, error) {
				v, ok := checked[c]
				if !ok {
					v.valid = c.row.Name == name && c.path != "" &&
						sameScanTarget(c.path, c.targetID, incomingPath, incomingTargetID) &&
						validateBoundScanTarget(c.path, c.targetID) == nil
					if v.valid {
						v.err = checkScanImportModeConflict(c.row, incomingMode)
					}
					checked[c] = v
				}
				return v.valid, nil
			})
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return domain.Command{}, err
			}
			check = func(c activeScanCandidate) (bool, error) {
				v, ok := checked[c]
				if !ok {
					return false, errScanCandidatesChanged
				}
				return v.valid, v.err
			}
		}

		err = r.withWriteTx(ctx, enqueue)
		if errors.Is(err, errScanCandidatesChanged) {
			continue
		}
		if err != nil {
			return domain.Command{}, err
		}
		break
	}

	if createdNew {
		r.publishCommandEvent(EventActionCreated, out)
		r.signalWake()
	}
	return out, nil
}

// GetCommand loads a single command by ID from SQLite.
func (r *CommandRunner) GetCommand(ctx context.Context, id int64) (domain.Command, error) {
	if r.store == nil {
		return domain.Command{}, errors.New("command runner requires store")
	}
	row, err := r.store.ReadQueries().GetCommand(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Command{}, fmt.Errorf("%w: %d", ErrCommandNotFound, id)
		}
		return domain.Command{}, fmt.Errorf("get command %d: %w", id, err)
	}
	return commandFromSQLC(row)
}

// ListCommands returns recent commands ordered newest first. The first
// page also holds every queued or running command, however old, so a
// caller can tell when nothing is left to run.
func (r *CommandRunner) ListCommands(ctx context.Context, limit, offset int) ([]domain.Command, error) {
	if r.store == nil {
		return nil, errors.New("command runner requires store")
	}
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := r.store.ReadQueries().ListCommands(ctx, sqlc.ListCommandsParams{
		Limit:  int64(limit),
		Offset: int64(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("list commands: %w", err)
	}
	if offset == 0 {
		active, err := r.store.ReadQueries().ListActiveCommands(ctx)
		if err != nil {
			return nil, fmt.Errorf("list active commands: %w", err)
		}
		rows = WithActiveCommands(rows, active)
	}
	out := make([]domain.Command, 0, len(rows))
	for _, row := range rows {
		cmd, cerr := commandFromSQLC(row)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, cmd)
	}
	return out, nil
}

// AbortCommand cancels a queued or running command and transitions it to aborted in SQLite.
func (r *CommandRunner) AbortCommand(ctx context.Context, id int64) (domain.Command, error) {
	if r.store == nil {
		return domain.Command{}, errors.New("command runner requires store")
	}

	for {
		if err := ctx.Err(); err != nil {
			return domain.Command{}, err
		}

		r.activeMu.Lock()
		entry := r.active[id]
		if entry != nil {
			entry.aborted.Store(true)
			entry.cancel()
		}
		r.activeMu.Unlock()

		if entry != nil {
			select {
			case <-entry.done:
				if entry.rolledBack.Load() {
					// The observed claim rolled back before committing status='started';
					// retry cancellation against SQLite or any replacement active claim.
					continue
				}
				return r.GetCommand(ctx, id)
			case <-ctx.Done():
				return domain.Command{}, ctx.Err()
			}
		}

		var (
			out     domain.Command
			changed bool
		)
		now := r.nowFn().UTC()
		err := r.withWriteTx(ctx, func(tx *sql.Tx, q *sqlc.Queries) error {
			row, gerr := q.GetCommand(ctx, id)
			if gerr != nil {
				if errors.Is(gerr, sql.ErrNoRows) {
					return fmt.Errorf("%w: %d", ErrCommandNotFound, id)
				}
				return fmt.Errorf("get command %d: %w", id, gerr)
			}
			cmd, cerr := commandFromSQLC(row)
			if cerr != nil {
				return cerr
			}
			if cmd.Status.IsTerminal() {
				return fmt.Errorf("%w: command %d is already %s", domain.ErrInvalidStateTransition, id, cmd.Status)
			}
			if cmd.Status == domain.CommandStatusStarted {
				// A worker is transitioning it right now; check active map on return.
				out = cmd
				return nil
			}
			if err := cmd.Abort(now, "Command aborted"); err != nil {
				return err
			}
			updated, uerr := updateCommandRow(ctx, q, cmd)
			if uerr != nil {
				return uerr
			}
			if r.isScanTargetReady() {
				if derr := deleteScanTargetTx(ctx, tx, cmd.ID); derr != nil {
					return derr
				}
			}
			out = updated
			changed = true
			return nil
		})
		if err != nil {
			return domain.Command{}, err
		}

		if !changed && out.Status == domain.CommandStatusStarted {
			// Re-check in case worker registered between our first check and WithTx.
			r.activeMu.Lock()
			entry = r.active[id]
			if entry != nil {
				entry.aborted.Store(true)
				entry.cancel()
			}
			r.activeMu.Unlock()
			if entry != nil {
				select {
				case <-entry.done:
					if entry.rolledBack.Load() {
						continue
					}
				case <-ctx.Done():
					return domain.Command{}, ctx.Err()
				}
			}
			cmd, gerr := r.GetCommand(ctx, id)
			if gerr != nil {
				return domain.Command{}, gerr
			}
			if cmd.Status == domain.CommandStatusQueued {
				continue
			}
			return cmd, nil
		}

		if changed {
			r.publishCommandEvent(EventActionUpdated, out)
		}
		return out, nil
	}
}

// BuildDeduplicationKey builds a deterministic deduplication key for command name and body JSON.
func BuildDeduplicationKey(name, bodyJSON string) (string, error) {
	trimmedName := strings.TrimSpace(name)
	switch trimmedName {
	case CommandMoviesSearch:
		var body MoviesSearchBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		return trimmedName + ":" + formatIDListKey(body.MovieIDs), nil
	case CommandRefreshMovie:
		var body RefreshMovieBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		return trimmedName + ":" + formatIDListKey(normalizeIDList(body.MovieID, body.MovieIDs)), nil
	case CommandRescanMovie:
		var body RescanMovieBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		return trimmedName + ":" + formatIDListKey(normalizeIDList(body.MovieID, body.MovieIDs)), nil
	case CommandRenameFiles:
		var body RenameFilesBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s:%d:%s", trimmedName, body.MovieID, formatIDListKey(body.Files)), nil
	case CommandRenameMovie:
		var body RenameMovieBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		return trimmedName + ":" + formatIDListKey(body.MovieIDs), nil
	case CommandDownloadedMoviesScan, CommandDownloadedEpisodesScan:
		_, cleanedPath, _, clientID, _, err := parseScanCommandTarget(trimmedName, bodyJSON)
		if err != nil {
			return "", err
		}
		return formatScanDeduplicationKey(trimmedName, cleanedPath, clientID), nil
	case CommandSeriesSearch:
		var body SeriesSearchBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		return trimmedName + ":" + formatIDListKey(normalizeIDList(body.SeriesID, body.SeriesIDs)), nil
	case CommandSeasonSearch:
		var body SeasonSearchBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s:%d:%d", trimmedName, body.SeriesID, body.SeasonNumber), nil
	case CommandEpisodeSearch:
		var body EpisodeSearchBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		return trimmedName + ":" + formatIDListKey(body.EpisodeIDs), nil
	case CommandMissingEpisodeSearch:
		var body MissingEpisodeSearchBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		if body.SeriesID > 0 {
			return fmt.Sprintf("%s:%d", trimmedName, body.SeriesID), nil
		}
		return trimmedName, nil
	case CommandRefreshSeries:
		var body RefreshSeriesBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		return trimmedName + ":" + formatIDListKey(normalizeIDList(body.SeriesID, body.SeriesIDs)), nil
	case CommandRescanSeries:
		var body RescanSeriesBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		return trimmedName + ":" + formatIDListKey(normalizeIDList(body.SeriesID, body.SeriesIDs)), nil
	case CommandRenameSeries:
		var body RenameSeriesBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return "", err
		}
		return fmt.Sprintf(
			"%s:%s:%s",
			trimmedName,
			formatIDListKey(normalizeIDList(body.SeriesID, body.SeriesIDs)),
			formatIDListKey(body.Files),
		), nil
	case CommandRssSync, CommandRefreshMonitoredDownloads, CommandHousekeeping:
		return trimmedName, nil
	default:
		if strings.TrimSpace(bodyJSON) == "" || strings.TrimSpace(bodyJSON) == "{}" {
			return trimmedName, nil
		}
		return trimmedName + ":" + strings.TrimSpace(bodyJSON), nil
	}
}

func (r *CommandRunner) reconcileInterruptedCommands(ctx context.Context) error {
	now := r.nowFn().UTC()
	var updated []domain.Command
	err := r.withWriteTx(ctx, func(tx *sql.Tx, q *sqlc.Queries) error {
		rows, err := q.ListActiveCommands(ctx)
		if err != nil {
			return fmt.Errorf("list active commands on startup: %w", err)
		}
		for _, row := range rows {
			cmd, cerr := commandFromSQLC(row)
			if cerr != nil {
				return cerr
			}
			if cmd.Status != domain.CommandStatusStarted {
				continue
			}
			if err := cmd.Fail(now, "interrupted before completion"); err != nil {
				return err
			}
			u, uerr := updateCommandRow(ctx, q, cmd)
			if uerr != nil {
				return uerr
			}
			if r.isScanTargetReady() {
				if derr := deleteScanTargetTx(ctx, tx, cmd.ID); derr != nil {
					return derr
				}
			}
			updated = append(updated, u)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, cmd := range updated {
		r.publishCommandEvent(EventActionUpdated, cmd)
	}
	return nil
}

func (r *CommandRunner) workerLoop(ctx context.Context, workerID int) {
	defer r.wg.Done()

	for {
		if ctx.Err() != nil {
			return
		}

		cmd, entry, ok, err := r.claimNextCommand(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		if !ok {
			if r.onWorkerIdle != nil {
				r.onWorkerIdle(workerID)
			}
			select {
			case <-ctx.Done():
				return
			case <-r.wakeCh:
			}
			continue
		}

		// Cascade wakeup to another idle worker so concurrently queued commands run in parallel.
		r.signalWake()
		if r.onAfterClaim != nil {
			r.onAfterClaim(cmd.ID)
		}
		r.executeClaimedCommand(ctx, cmd, entry)
	}
}

func (r *CommandRunner) claimNextCommand(runnerCtx context.Context) (domain.Command, *activeCommand, bool, error) {
	var claimed domain.Command
	var entry *activeCommand
	var found bool
	now := r.nowFn().UTC()

	err := r.store.WithTx(runnerCtx, func(q *sqlc.Queries) error {
		rows, err := q.ListActiveCommands(runnerCtx)
		if err != nil {
			return fmt.Errorf("list queued commands: %w", err)
		}
		for _, row := range rows {
			if row.Status != string(domain.CommandStatusQueued) {
				continue
			}
			cmd, cerr := commandFromSQLC(row)
			if cerr != nil {
				return cerr
			}
			if err := cmd.Start(now); err != nil {
				return err
			}
			updated, uerr := updateCommandRow(runnerCtx, q, cmd)
			if uerr != nil {
				return uerr
			}

			// Register activeCommand while still holding the SQLite write transaction so
			// AbortCommand cannot observe status='started' before r.active[id] exists.
			cmdCtx, cancel := context.WithCancel(runnerCtx)
			ent := &activeCommand{
				ctx:    cmdCtx,
				cancel: cancel,
				done:   make(chan struct{}),
			}
			r.activeMu.Lock()
			r.active[updated.ID] = ent
			r.activeMu.Unlock()

			claimed = updated
			entry = ent
			found = true
			if r.onBeforeClaimCommit != nil {
				if hookErr := r.onBeforeClaimCommit(updated.ID); hookErr != nil {
					return hookErr
				}
			}
			return nil
		}
		return nil
	})
	if err != nil {
		if entry != nil {
			entry.rolledBack.Store(true)
			entry.cancel()
			r.activeMu.Lock()
			if r.active[claimed.ID] == entry {
				delete(r.active, claimed.ID)
			}
			r.activeMu.Unlock()
			close(entry.done)
		}
		return domain.Command{}, nil, false, err
	}
	if found {
		r.publishCommandEvent(EventActionUpdated, claimed)
	}
	return claimed, entry, found, nil
}

func (r *CommandRunner) executeClaimedCommand(runnerCtx context.Context, cmd domain.Command, entry *activeCommand) {
	defer func() {
		entry.cancel()
		r.activeMu.Lock()
		if r.active[cmd.ID] == entry {
			delete(r.active, cmd.ID)
		}
		r.activeMu.Unlock()
		close(entry.done)
	}()

	var (
		msg     string
		execErr error
	)
	if !entry.aborted.Load() {
		handler, ok := r.getHandler(cmd.Name)
		if !ok {
			execErr = fmt.Errorf("%w: %s", ErrUnknownCommand, cmd.Name)
		} else {
			execCmd, bindErr := r.bindScanCommandForExecution(entry.ctx, cmd)
			if bindErr != nil {
				execErr = bindErr
			} else {
				msg, execErr = handler(entry.ctx, execCmd)
			}
		}
	}

	now := r.nowFn().UTC()
	var transitionErr error
	switch {
	case entry.aborted.Load():
		transitionErr = cmd.Abort(now, "Command aborted")
	case execErr != nil && (errors.Is(execErr, context.Canceled) && runnerCtx.Err() != nil):
		transitionErr = cmd.Abort(now, "Command aborted during shutdown")
	case execErr != nil:
		transitionErr = cmd.Fail(now, execErr.Error())
	default:
		transitionErr = cmd.Complete(now, msg)
	}
	if transitionErr != nil {
		return
	}

	// Use a short non-cancelled context when persisting terminal state during runner shutdown
	// so started commands do not stay stuck in 'started'.
	persistCtx, persistCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer persistCancel()

	var persisted domain.Command
	err := r.withWriteTx(persistCtx, func(tx *sql.Tx, q *sqlc.Queries) error {
		updated, uerr := updateCommandRow(persistCtx, q, cmd)
		if uerr != nil {
			return uerr
		}
		if r.isScanTargetReady() {
			if derr := deleteScanTargetTx(persistCtx, tx, cmd.ID); derr != nil {
				return derr
			}
		}
		persisted = updated
		return nil
	})
	if err == nil {
		r.publishCommandEvent(EventActionUpdated, persisted)
	}
}

func (r *CommandRunner) signalWake() {
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
}

func (r *CommandRunner) hasHandler(name string) bool {
	r.handlersMu.RLock()
	defer r.handlersMu.RUnlock()
	_, ok := r.handlers[name]
	return ok
}

func (r *CommandRunner) getHandler(name string) (CommandHandler, bool) {
	r.handlersMu.RLock()
	defer r.handlersMu.RUnlock()
	h, ok := r.handlers[name]
	return h, ok
}

func (r *CommandRunner) publishCommandEvent(action EventAction, cmd domain.Command) {
	if r.bus != nil {
		r.bus.Publish(Event{
			Type:     EventCommand,
			Action:   action,
			Resource: cmd,
		})
	}
}

func resolveBodyJSON(body any, bodyJSON string) (string, error) {
	if strings.TrimSpace(bodyJSON) != "" {
		var raw json.RawMessage
		if err := json.Unmarshal([]byte(bodyJSON), &raw); err != nil {
			return "", fmt.Errorf("invalid command body JSON: %w", err)
		}
		return strings.TrimSpace(bodyJSON), nil
	}
	if body == nil {
		return "{}", nil
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	if len(encoded) == 0 || string(encoded) == "null" {
		return "{}", nil
	}
	return string(encoded), nil
}

func decodeCommandBody(bodyJSON string, out any) error {
	trimmed := strings.TrimSpace(bodyJSON)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return nil
	}
	return json.Unmarshal([]byte(trimmed), out)
}

func normalizeIDList(single int64, list []int64) []int64 {
	seen := make(map[int64]struct{}, len(list)+1)
	var out []int64
	if single > 0 {
		seen[single] = struct{}{}
		out = append(out, single)
	}
	for _, id := range list {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func formatIDListKey(ids []int64) string {
	norm := normalizeIDList(0, ids)
	if len(norm) == 0 {
		return "all"
	}
	parts := make([]string, len(norm))
	for i, id := range norm {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

func updateCommandRow(ctx context.Context, q *sqlc.Queries, cmd domain.Command) (domain.Command, error) {
	row, err := q.UpdateCommandStatus(ctx, sqlc.UpdateCommandStatusParams{
		Status:    string(cmd.Status),
		Message:   cmd.Message,
		Exception: cmd.Exception,
		StartedAt: nullTimeStr(cmd.StartedAt),
		EndedAt:   nullTimeStr(cmd.EndedAt),
		ID:        cmd.ID,
	})
	if err != nil {
		return domain.Command{}, fmt.Errorf("update command %d status: %w", cmd.ID, err)
	}
	return commandFromSQLC(row)
}

func commandFromSQLC(row sqlc.Command) (domain.Command, error) {
	queuedAt, err := parseTimestamp(row.QueuedAt)
	if err != nil {
		return domain.Command{}, fmt.Errorf("parse queued_at for command %d: %w", row.ID, err)
	}
	var startedAt *time.Time
	if row.StartedAt.Valid && strings.TrimSpace(row.StartedAt.String) != "" {
		t, err := parseTimestamp(row.StartedAt.String)
		if err != nil {
			return domain.Command{}, fmt.Errorf("parse started_at for command %d: %w", row.ID, err)
		}
		startedAt = &t
	}
	var endedAt *time.Time
	if row.EndedAt.Valid && strings.TrimSpace(row.EndedAt.String) != "" {
		t, err := parseTimestamp(row.EndedAt.String)
		if err != nil {
			return domain.Command{}, fmt.Errorf("parse ended_at for command %d: %w", row.ID, err)
		}
		endedAt = &t
	}
	return domain.Command{
		ID:               row.ID,
		Name:             row.Name,
		BodyJSON:         row.BodyJson,
		Priority:         int(row.Priority),
		Status:           domain.CommandStatus(row.Status),
		Trigger:          domain.CommandTrigger(row.TriggerSource),
		DeduplicationKey: row.DeduplicationKey,
		Message:          row.Message,
		Exception:        row.Exception,
		QueuedAt:         queuedAt,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
	}, nil
}

func (r *CommandRunner) withWriteTx(ctx context.Context, fn func(tx *sql.Tx, q *sqlc.Queries) error) error {
	tx, err := r.store.WriterDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin write tx: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()
	if err := fn(tx, sqlc.New(tx)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit write tx: %w", err)
	}
	return nil
}

const activeScanCommandByTargetSQL = `
SELECT c.id, c.name, c.body_json, c.priority, c.status, c.trigger_source,
       c.deduplication_key, c.message, c.exception, c.queued_at, c.started_at, c.ended_at,
       t.scan_target, t.scan_target_id
FROM command_scan_targets t
JOIN commands c ON c.id = t.command_id
WHERE t.name = ? AND t.scan_target = ? AND (t.scan_target_id = '' OR t.scan_target_id = ?)
  AND c.status IN ('queued', 'started')
ORDER BY c.id DESC
`

const activeScanCommandByTargetIDSQL = `
SELECT c.id, c.name, c.body_json, c.priority, c.status, c.trigger_source,
       c.deduplication_key, c.message, c.exception, c.queued_at, c.started_at, c.ended_at,
       t.scan_target, t.scan_target_id
FROM command_scan_targets t
JOIN commands c ON c.id = t.command_id
WHERE t.name = ? AND t.scan_target_id = ? AND t.scan_target_id != '' AND c.status IN ('queued', 'started')
ORDER BY c.id DESC
`

func (r *CommandRunner) isScanTargetReady() bool {
	return r.scanTargetReady.Load()
}

func (r *CommandRunner) ensureScanTargetIndex(ctx context.Context) error {
	if r.scanTargetReady.Load() {
		return nil
	}
	r.scanTargetMu.Lock()
	defer r.scanTargetMu.Unlock()
	if r.scanTargetReady.Load() {
		return nil
	}
	if r.onBeforeScanIndexWrite != nil {
		r.onBeforeScanIndexWrite()
	}

	if err := r.withWriteTx(ctx, func(tx *sql.Tx, _ *sqlc.Queries) error {
		const createTableDDL = `
CREATE TABLE IF NOT EXISTS command_scan_targets (
	command_id INTEGER PRIMARY KEY REFERENCES commands(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	scan_target TEXT NOT NULL,
	scan_target_id TEXT NOT NULL DEFAULT ''
);
`
		if _, err := tx.ExecContext(ctx, createTableDDL); err != nil {
			return fmt.Errorf("create command_scan_targets table: %w", err)
		}

		// Upgrade pre-existing command_scan_targets tables that predate scan_target_id.
		hasTargetIDCol, err := tableHasColumnTx(ctx, tx, "command_scan_targets", "scan_target_id")
		if err != nil {
			return fmt.Errorf("inspect command_scan_targets columns: %w", err)
		}
		if !hasTargetIDCol {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE command_scan_targets ADD COLUMN scan_target_id TEXT NOT NULL DEFAULT ''`); err != nil {
				return fmt.Errorf("add scan_target_id column: %w", err)
			}
		}

		const createIndexesDDL = `
CREATE INDEX IF NOT EXISTS idx_command_scan_targets_name_target
	ON command_scan_targets(name, scan_target);
CREATE INDEX IF NOT EXISTS idx_command_scan_targets_name_target_id
	ON command_scan_targets(name, scan_target_id)
	WHERE scan_target_id != '';
CREATE INDEX IF NOT EXISTS idx_commands_active_scan_name
	ON commands(name, status)
	WHERE status IN ('queued', 'started');
`
		if _, err := tx.ExecContext(ctx, createIndexesDDL); err != nil {
			return fmt.Errorf("create command_scan_targets indexes: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `
DELETE FROM command_scan_targets
WHERE command_id IN (
	SELECT t.command_id
	FROM command_scan_targets t
	JOIN commands c ON c.id = t.command_id
	WHERE c.status NOT IN ('queued', 'started')
)`); err != nil {
			return fmt.Errorf("prune inactive scan command targets: %w", err)
		}

		return nil
	}); err != nil {
		return err
	}

	if err := r.backfillActiveScanTargets(ctx); err != nil {
		return err
	}

	r.scanTargetReady.Store(true)
	return nil
}

func (r *CommandRunner) backfillActiveScanTargets(ctx context.Context) error {
	rows, err := r.store.ReaderDB().QueryContext(ctx, `
SELECT c.id, c.name, c.body_json, COALESCE(t.scan_target, ''), t.command_id IS NOT NULL
FROM commands c
LEFT JOIN command_scan_targets t ON t.command_id = c.id
WHERE c.status IN ('queued', 'started')
  AND c.name IN (?, ?)
  AND (t.command_id IS NULL OR t.scan_target_id = '')
`, CommandDownloadedMoviesScan, CommandDownloadedEpisodesScan)
	if err != nil {
		return fmt.Errorf("list unindexed active scan commands: %w", err)
	}
	type backfillRow struct {
		id       int64
		name     string
		bodyJSON string
		target   string
		targetID string
		indexed  bool
	}
	var pending []backfillRow
	for rows.Next() {
		var br backfillRow
		if err := rows.Scan(&br.id, &br.name, &br.bodyJSON, &br.target, &br.indexed); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan unindexed active scan command: %w", err)
		}
		pending = append(pending, br)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate unindexed active scan commands: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close unindexed active scan commands: %w", err)
	}

	for i := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		br := &pending[i]
		if br.indexed {
			if br.target != "" && validateBoundScanTarget(br.target, "") == nil {
				br.targetID = scanTargetFileIdentity(br.target)
			}
			continue
		}
		_, br.target, br.targetID, _, _, _ = parseScanCommandTarget(br.name, br.bodyJSON)
	}
	pending = slices.DeleteFunc(pending, func(br backfillRow) bool {
		return br.target == "" || (br.indexed && br.targetID == "")
	})
	if len(pending) == 0 {
		return nil
	}

	return r.withWriteTx(ctx, func(tx *sql.Tx, _ *sqlc.Queries) error {
		for _, br := range pending {
			if br.indexed {
				if _, err := tx.ExecContext(ctx, `UPDATE command_scan_targets SET scan_target_id = ?
WHERE command_id = ? AND scan_target = ? AND scan_target_id = ''
  AND EXISTS (SELECT 1 FROM commands WHERE id = ? AND status IN ('queued', 'started'))`,
					br.targetID, br.id, br.target, br.id); err != nil {
					return fmt.Errorf("backfill scan_target_id for %d: %w", br.id, err)
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO command_scan_targets (command_id, name, scan_target, scan_target_id)
SELECT id, name, ?, ? FROM commands WHERE id = ? AND name = ? AND body_json = ? AND status IN ('queued', 'started')`,
				br.target, br.targetID, br.id, br.name, br.bodyJSON); err != nil {
				return fmt.Errorf("backfill scan command target for %d: %w", br.id, err)
			}
		}
		return nil
	})
}

func tableHasColumnTx(ctx context.Context, tx *sql.Tx, tableName, colName string) (bool, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", tableName))
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if strings.EqualFold(name, colName) {
			return true, nil
		}
	}
	return false, rows.Err()
}

var errScanCandidatesChanged = errors.New("active scan candidates changed")

type activeScanCandidate struct {
	row      sqlc.Command
	path     string
	targetID string
}

func findActiveScanCandidate(ctx context.Context, db sqlc.DBTX, dedupKey, name, target, targetID string, check func(activeScanCandidate) (bool, error)) (sqlc.Command, error) {
	row, err := sqlc.New(db).GetActiveCommandByDedupKey(ctx, dedupKey)
	if err == nil {
		c := activeScanCandidate{row: row}
		err := db.QueryRowContext(ctx,
			`SELECT scan_target, scan_target_id FROM command_scan_targets WHERE command_id = ?`, row.ID,
		).Scan(&c.path, &c.targetID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return sqlc.Command{}, fmt.Errorf("load bound scan target for command %d: %w", row.ID, err)
		}
		if ok, err := check(c); err != nil || ok {
			return c.row, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return sqlc.Command{}, fmt.Errorf("lookup active command by deduplication key: %w", err)
	}

	// Also match indexed paths and filesystem identities across client IDs and custom deduplication keys.
	rows, err := db.QueryContext(ctx, activeScanCommandByTargetSQL, name, target, targetID)
	if err != nil {
		return sqlc.Command{}, err
	}
	row, err = findCheckedScanCandidate(rows, check)
	if !errors.Is(err, sql.ErrNoRows) || targetID == "" {
		return row, err
	}
	rows, err = db.QueryContext(ctx, activeScanCommandByTargetIDSQL, name, targetID)
	if err != nil {
		return sqlc.Command{}, err
	}
	return findCheckedScanCandidate(rows, check)
}

func findCheckedScanCandidate(rows *sql.Rows, check func(activeScanCandidate) (bool, error)) (sqlc.Command, error) {
	candidates, err := readActiveScanCandidates(rows)
	if err != nil {
		return sqlc.Command{}, err
	}
	for _, c := range candidates {
		if ok, err := check(c); err != nil || ok {
			return c.row, err
		}
	}
	return sqlc.Command{}, sql.ErrNoRows
}

func readActiveScanCandidates(rows *sql.Rows) ([]activeScanCandidate, error) {
	defer func() { _ = rows.Close() }()
	var candidates []activeScanCandidate
	for rows.Next() {
		var c activeScanCandidate
		row := &c.row
		if err := rows.Scan(
			&row.ID, &row.Name, &row.BodyJson, &row.Priority, &row.Status, &row.TriggerSource,
			&row.DeduplicationKey, &row.Message, &row.Exception, &row.QueuedAt, &row.StartedAt, &row.EndedAt,
			&c.path, &c.targetID,
		); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}

func (r *CommandRunner) bindScanCommandForExecution(ctx context.Context, cmd domain.Command) (domain.Command, error) {
	if !isScanCommandName(cmd.Name) {
		return cmd, nil
	}
	if err := r.ensureScanTargetIndex(ctx); err != nil {
		return domain.Command{}, err
	}
	var boundTarget, boundTargetID string
	err := r.store.ReaderDB().QueryRowContext(
		ctx,
		`SELECT scan_target, scan_target_id FROM command_scan_targets WHERE command_id = ?`,
		cmd.ID,
	).Scan(&boundTarget, &boundTargetID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return cmd, nil
		}
		return domain.Command{}, fmt.Errorf("load bound scan target for command %d: %w", cmd.ID, err)
	}
	if boundTarget == "" {
		return cmd, nil
	}
	if hasScanDotDotSegment(boundTarget) {
		return domain.Command{}, fmt.Errorf("%w: '..' segment in bound scan target %q for command %d", importer.ErrPathTraversal, boundTarget, cmd.ID)
	}
	if err := validateBoundScanTarget(boundTarget, boundTargetID); err != nil {
		return domain.Command{}, fmt.Errorf("validate bound scan target for command %d: %w", cmd.ID, err)
	}
	rewritten, err := rewriteScanBodyPath(cmd.BodyJSON, boundTarget)
	if err != nil {
		return domain.Command{}, fmt.Errorf("bind scan path for command %d: %w", cmd.ID, err)
	}
	execCmd := cmd
	execCmd.BodyJSON = rewritten
	return execCmd, nil
}

func rewriteScanBodyPath(bodyJSON, boundPath string) (string, error) {
	if boundPath == "" {
		return bodyJSON, nil
	}
	payload := make(map[string]json.RawMessage)
	if err := decodeCommandBody(bodyJSON, &payload); err != nil {
		return "", err
	}
	for k := range payload {
		if strings.EqualFold(k, "path") {
			delete(payload, k)
		}
	}
	encodedPath, err := json.Marshal(boundPath)
	if err != nil {
		return "", err
	}
	payload["path"] = encodedPath
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func deleteScanTargetTx(ctx context.Context, tx *sql.Tx, commandID int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM command_scan_targets WHERE command_id = ?`, commandID)
	return err
}

func isScanCommandName(name string) bool {
	trimmed := strings.TrimSpace(name)
	return trimmed == CommandDownloadedMoviesScan || trimmed == CommandDownloadedEpisodesScan
}

func formatScanDeduplicationKey(name, cleanedPath string, clientID int64) string {
	trimmedName := strings.TrimSpace(name)
	if cleanedPath != "" {
		return fmt.Sprintf("%s:path:%s", trimmedName, cleanedPath)
	}
	return fmt.Sprintf("%s:%d:all", trimmedName, clientID)
}

func hasScanDotDotSegment(p string) bool {
	parts := strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	for _, seg := range parts {
		if seg == ".." {
			return true
		}
	}
	return false
}

func normalizeScanTargetPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	if hasScanDotDotSegment(raw) {
		return "", fmt.Errorf("%w: '..' segment in scan path %q", importer.ErrPathTraversal, raw)
	}
	absPath, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("make scan path %q absolute: %w", raw, err)
	}
	if resolved, err := resolvePathForScanIdentity(absPath); err == nil && resolved != "" {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(absPath), nil
}

func validateBoundScanTarget(boundPath, boundID string) error {
	resolved, err := resolvePathForScanIdentity(boundPath)
	if err != nil {
		return fmt.Errorf("resolve bound scan target %q: %w", boundPath, err)
	}
	if filepath.Clean(resolved) != filepath.Clean(boundPath) {
		return fmt.Errorf("bound scan target %q symlink target changed", boundPath)
	}
	if boundID != "" && scanTargetFileIdentity(boundPath) != boundID {
		return fmt.Errorf("bound scan target %q filesystem identity changed", boundPath)
	}
	return nil
}

func resolvePathForScanIdentity(absPath string) (string, error) {
	cur := filepath.Clean(absPath)
	var missing []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			resolved, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor for %q", absPath)
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}

func parseScanCommandTarget(name, bodyJSON string) (isScan bool, cleanedPath string, targetID string, clientID int64, mode string, err error) {
	switch strings.TrimSpace(name) {
	case CommandDownloadedMoviesScan:
		var body DownloadedMoviesScanBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return false, "", "", 0, "", err
		}
		normPath, err := normalizeScanTargetPath(body.Path)
		if err != nil {
			return false, "", "", 0, "", err
		}
		return true, normPath, scanTargetFileIdentity(normPath), body.DownloadClientID, normalizeScanImportMode(body.ImportMode), nil
	case CommandDownloadedEpisodesScan:
		var body DownloadedEpisodesScanBody
		if err := decodeCommandBody(bodyJSON, &body); err != nil {
			return false, "", "", 0, "", err
		}
		normPath, err := normalizeScanTargetPath(body.Path)
		if err != nil {
			return false, "", "", 0, "", err
		}
		return true, normPath, scanTargetFileIdentity(normPath), body.DownloadClientID, normalizeScanImportMode(body.ImportMode), nil
	default:
		return false, "", "", 0, "", nil
	}
}

// Filesystem identity narrows alias candidates but cannot distinguish hard-link names.
func sameScanTarget(path, id, incomingPath, incomingID string) bool {
	if path == incomingPath {
		return id == "" || id == incomingID
	}
	if id == "" || id != incomingID {
		return false
	}
	name, incomingName := filepath.Base(path), filepath.Base(incomingPath)
	if !strings.EqualFold(name, incomingName) {
		return false
	}
	dir, incomingDir := filepath.Dir(path), filepath.Dir(incomingPath)
	if dir != incomingDir {
		parent, err := os.Stat(dir)
		incomingParent, incomingErr := os.Stat(incomingDir)
		if err != nil || incomingErr != nil || !os.SameFile(parent, incomingParent) {
			return false
		}
	}
	if name == incomingName {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	matches := 0
	for _, entry := range entries {
		if strings.EqualFold(entry.Name(), name) {
			matches++
		}
	}
	return matches == 1
}

func checkScanImportModeConflict(existing sqlc.Command, incomingMode string) error {
	var body struct {
		ImportMode string `json:"importMode"`
	}
	if err := decodeCommandBody(existing.BodyJson, &body); err != nil {
		return err
	}
	if prevMode := normalizeScanImportMode(body.ImportMode); prevMode != incomingMode {
		return fmt.Errorf("%w: active %s command %d uses importMode=%q, cannot enqueue importMode=%q for the same path", ErrCommandConflict, existing.Name, existing.ID, prevMode, incomingMode)
	}
	return nil
}

func normalizeScanImportMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "move":
		return "move"
	case "copy":
		return "copy"
	case "hardlink":
		return "hardlink"
	default:
		return "auto"
	}
}

func nullTimeStr(t *time.Time) sql.NullString {
	if t == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: t.UTC().Format(time.RFC3339Nano), Valid: true}
}

func parseTimestamp(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// partialProgress is a command's error after it did part of its work:
// what it finished, in format, then what stopped it.
func partialProgress(err error, done int, format string) error {
	if done <= 0 {
		return err
	}
	return fmt.Errorf(format+" before an error: %w", done, err)
}

// WithActiveCommands adds to a newest-first page of commands the active
// ones it does not hold, keeping the order by ID, newest first.
func WithActiveCommands(page, active []sqlc.Command) []sqlc.Command {
	seen := make(map[int64]bool, len(page))
	for _, c := range page {
		seen[c.ID] = true
	}
	out := page
	for _, c := range active {
		if !seen[c.ID] {
			out = append(out, c)
		}
	}
	slices.SortStableFunc(out, func(a, b sqlc.Command) int { return cmp.Compare(b.ID, a.ID) })
	return out
}
