package notify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

const scriptWaitDelay = 250 * time.Millisecond

var (
	// ErrInvalidScript indicates the configured script path is missing, a directory, or not executable.
	ErrInvalidScript = errors.New("invalid custom script")
)

type customScriptNotifier struct {
	cfg            domain.NotificationConfig
	settings       domain.CustomScriptSettings
	timeout        time.Duration
	maxOutputBytes int64
	baseRed        *config.Redactor
	opts           options
}

func newCustomScriptNotifier(cfg domain.NotificationConfig, settings domain.CustomScriptSettings, o options) (*customScriptNotifier, error) {
	if strings.TrimSpace(settings.Path) == "" {
		return nil, fmt.Errorf("custom script %q: %w: empty path", cfg.Name, ErrInvalidScript)
	}
	timeout := o.timeout
	if timeout <= 0 {
		timeout = defaultScriptTimeout
	}
	maxOutput := o.maxOutputBytes
	if maxOutput <= 0 {
		maxOutput = defaultMaxOutputBytes
	}
	return &customScriptNotifier{
		cfg:            cfg,
		settings:       settings,
		timeout:        timeout,
		maxOutputBytes: maxOutput,
		baseRed:        o.redactor,
		opts:           o,
	}, nil
}

func (s *customScriptNotifier) Config() domain.NotificationConfig {
	return s.cfg
}

func (s *customScriptNotifier) Test(ctx context.Context) error {
	return s.Notify(ctx, Event{Type: EventTest})
}

func (s *customScriptNotifier) Notify(ctx context.Context, event Event) error {
	scriptPath, err := validateScriptPath(s.settings.Path)
	if err != nil {
		return combineRedactor(s.baseRed, nil, fmt.Errorf("custom script %q: %w", s.cfg.Name, err))
	}

	ev := s.opts.normalizeEvent(event)

	runCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	stdoutBuf := limitedWriter{remaining: s.maxOutputBytes}
	stderrBuf := limitedWriter{remaining: s.maxOutputBytes}

	// Execute script directly with explicit argv; never invoke a shell.
	cmd := exec.CommandContext(runCtx, scriptPath)
	cmd.WaitDelay = scriptWaitDelay
	cmd.Env = buildScriptEnv(os.Environ(), ev)
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	waitErr := cmd.Run()

	if runCtx.Err() != nil {
		return combineRedactor(s.baseRed, nil, fmt.Errorf("custom script %q timed out or cancelled: %w", s.cfg.Name, runCtx.Err()))
	}
	if waitErr != nil {
		diag := strings.TrimSpace(stderrBuf.buf.String())
		if diag == "" {
			diag = strings.TrimSpace(stdoutBuf.buf.String())
		}
		if diag != "" {
			return combineRedactor(s.baseRed, nil, fmt.Errorf("custom script %q failed: %w (%s)", s.cfg.Name, waitErr, diag))
		}
		return combineRedactor(s.baseRed, nil, fmt.Errorf("custom script %q failed: %w", s.cfg.Name, waitErr))
	}
	return nil
}

type limitedWriter struct {
	buf       bytes.Buffer
	remaining int64
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.remaining > 0 {
		n := int64(len(p))
		if n > w.remaining {
			n = w.remaining
		}
		_, _ = w.buf.Write(p[:n])
		w.remaining -= n
	}
	return len(p), nil
}

func validateScriptPath(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidScript)
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidScript, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%w: %q is a directory", ErrInvalidScript, trimmed)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %q is not a regular file", ErrInvalidScript, trimmed)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%w: %q is not executable", ErrInvalidScript, trimmed)
	}
	return trimmed, nil
}

func buildScriptEnv(baseEnv []string, ev Event) []string {
	env := make([]string, 0, len(baseEnv)+48)
	for _, entry := range baseEnv {
		lower := strings.ToLower(entry)
		if strings.HasPrefix(lower, "radarr_") || strings.HasPrefix(lower, "sonarr_") || strings.HasPrefix(lower, "telecine_") {
			continue
		}
		env = append(env, entry)
	}

	isSeries := ev.isSeriesEvent()
	arrPrefix := "radarr_"
	eventTypeName := ev.Type.RadarrEventType()
	if isSeries {
		arrPrefix = "sonarr_"
		eventTypeName = ev.Type.SonarrEventType()
	}

	addPair := func(suffix, val string) {
		clean := sanitizeEnvValue(val)
		env = append(env, arrPrefix+suffix+"="+clean)
		env = append(env, "telecine_"+suffix+"="+clean)
	}

	addPair("eventtype", eventTypeName)
	addPair("instancename", ev.InstanceName)
	if ev.ApplicationURL != "" {
		addPair("applicationurl", ev.ApplicationURL)
	}

	if ev.Movie != nil {
		m := ev.Movie
		addPair("movie_id", strconv.FormatInt(m.ID, 10))
		addPair("movie_title", m.Title)
		if m.OriginalTitle != "" {
			addPair("movie_originaltitle", m.OriginalTitle)
		}
		addPair("movie_year", strconv.Itoa(m.Year))
		addPair("movie_path", m.Path)
		addPair("movie_tmdbid", strconv.Itoa(m.TMDBID))
		if m.IMDbID != "" {
			addPair("movie_imdbid", m.IMDbID)
		}
		if len(m.Genres) > 0 {
			addPair("movie_genres", strings.Join(m.Genres, "|"))
		}
		if m.Overview != "" {
			addPair("movie_overview", m.Overview)
		}
		if m.InCinemas != nil {
			addPair("movie_in_cinemas_date", m.InCinemas.UTC().Format(time.RFC3339))
		}
		if m.PhysicalRelease != nil {
			addPair("movie_physical_release_date", m.PhysicalRelease.UTC().Format(time.RFC3339))
		}
	}

	if ev.Series != nil {
		s := ev.Series
		addPair("series_id", strconv.FormatInt(s.ID, 10))
		addPair("series_title", s.Title)
		addPair("series_path", s.Path)
		addPair("series_tvdbid", strconv.Itoa(s.TVDBID))
		if s.IMDbID != "" {
			addPair("series_imdbid", s.IMDbID)
		}
		if s.SeriesType != "" {
			addPair("series_type", string(s.SeriesType))
		}
		if s.TMDBID > 0 {
			addPair("series_tmdbid", strconv.Itoa(s.TMDBID))
		}
		if s.TVMazeID > 0 {
			addPair("series_tvmazeid", strconv.Itoa(s.TVMazeID))
		}
		if s.Year > 0 {
			addPair("series_year", strconv.Itoa(s.Year))
		}
		if len(s.Genres) > 0 {
			addPair("series_genres", strings.Join(s.Genres, "|"))
		}
		if s.Overview != "" {
			addPair("series_overview", s.Overview)
		}
	}

	if ev.MovieFile != nil {
		mf := ev.MovieFile
		addPair("moviefile_id", strconv.FormatInt(mf.ID, 10))
		addPair("moviefile_path", mf.Path)
		addPair("moviefile_relativepath", mf.RelativePath)
		addPair("moviefile_quality", mf.Quality.Quality.Name)
		addPair("moviefile_qualityversion", strconv.Itoa(mf.Quality.Revision.Version))
		if mf.ReleaseGroup != "" {
			addPair("moviefile_releasegroup", mf.ReleaseGroup)
		}
		if mf.SceneName != "" {
			addPair("moviefile_scenename", mf.SceneName)
		}
		if mf.Edition != "" {
			addPair("moviefile_edition", mf.Edition)
		}
		addPair("moviefile_size", strconv.FormatInt(mf.Size, 10))
	}

	if ev.EpisodeFile != nil {
		ef := ev.EpisodeFile
		addPair("episodefile_id", strconv.FormatInt(ef.ID, 10))
		addPair("episodefile_path", ef.Path)
		addPair("episodefile_relativepath", ef.RelativePath)
		addPair("episodefile_seasonnumber", strconv.Itoa(ef.SeasonNumber))
		addPair("episodefile_quality", ef.Quality.Quality.Name)
		addPair("episodefile_qualityversion", strconv.Itoa(ef.Quality.Revision.Version))
		if ef.ReleaseGroup != "" {
			addPair("episodefile_releasegroup", ef.ReleaseGroup)
		}
		if ef.SceneName != "" {
			addPair("episodefile_scenename", ef.SceneName)
		}
		addPair("episodefile_size", strconv.FormatInt(ef.Size, 10))
		if len(ev.Episodes) > 0 {
			epNums, airDates, titles := collectEpisodeLists(ev.Episodes)
			addPair("episodefile_episodecount", strconv.Itoa(len(ev.Episodes)))
			addPair("episodefile_episodenumbers", epNums)
			if airDates != "" {
				addPair("episodefile_episodeairdates", airDates)
			}
			if titles != "" {
				addPair("episodefile_episodetitles", titles)
			}
		}
	}

	if ev.Release != nil {
		rel := ev.Release
		addPair("release_title", rel.Title)
		addPair("release_size", strconv.FormatInt(rel.Size, 10))
		if rel.Indexer != "" {
			addPair("release_indexer", rel.Indexer)
		}
		if isSeries && len(ev.Episodes) > 0 {
			epNums, airDates, titles := collectEpisodeLists(ev.Episodes)
			addPair("release_seasonnumber", strconv.Itoa(ev.Episodes[0].SeasonNumber))
			addPair("release_episodecount", strconv.Itoa(len(ev.Episodes)))
			addPair("release_episodenumbers", epNums)
			if airDates != "" {
				addPair("release_episodeairdates", airDates)
			}
			if titles != "" {
				addPair("release_episodetitles", titles)
			}
		}
	}

	if ev.DownloadClient != "" {
		addPair("download_client", ev.DownloadClient)
	}
	if ev.DownloadID != "" {
		addPair("download_id", ev.DownloadID)
	}
	addPair("isupgrade", strconv.FormatBool(ev.isUpgrade()))

	appendDeletedFileEnvPairs(addPair, ev.DeletedFiles, ev.DeletedEpisodeFiles)

	if ev.Type == EventHealthIssue {
		addPair("health_issue_level", ev.HealthLevel)
		addPair("health_issue_message", ev.HealthMessage)
	}
	if ev.Type == EventHealthRestored {
		addPair("health_restored_level", ev.HealthLevel)
		addPair("health_restored_message", ev.HealthMessage)
	}

	return env
}

func collectEpisodeLists(episodes []domain.Episode) (numbers, airDates, titles string) {
	epNums := make([]string, 0, len(episodes))
	epDates := make([]string, 0, len(episodes))
	epTitles := make([]string, 0, len(episodes))
	for _, ep := range episodes {
		epNums = append(epNums, strconv.Itoa(ep.EpisodeNumber))
		if ep.AirDate != "" {
			epDates = append(epDates, ep.AirDate)
		}
		if ep.Title != "" {
			epTitles = append(epTitles, ep.Title)
		}
	}
	return strings.Join(epNums, ","), strings.Join(epDates, ","), strings.Join(epTitles, "|")
}

func appendDeletedFileEnvPairs(addPair func(string, string), movieFiles []domain.MovieFile, episodeFiles []domain.EpisodeFile) {
	relPaths := make([]string, 0, len(movieFiles)+len(episodeFiles))
	absPaths := make([]string, 0, len(movieFiles)+len(episodeFiles))
	for _, df := range movieFiles {
		if df.RelativePath != "" {
			relPaths = append(relPaths, df.RelativePath)
		}
		if df.Path != "" {
			absPaths = append(absPaths, df.Path)
		}
	}
	for _, df := range episodeFiles {
		if df.RelativePath != "" {
			relPaths = append(relPaths, df.RelativePath)
		}
		if df.Path != "" {
			absPaths = append(absPaths, df.Path)
		}
	}
	if len(relPaths) > 0 {
		addPair("deletedrelativepaths", strings.Join(relPaths, "|"))
	}
	if len(absPaths) > 0 {
		addPair("deletedpaths", strings.Join(absPaths, "|"))
	}
}

func sanitizeEnvValue(val string) string {
	return strings.ReplaceAll(val, "\x00", "")
}
