package v3

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

func (s *Server) registerSystemRoutes() {
	s.mux.HandleFunc("GET /api/v3/system/status", s.handleSystemStatus)
	s.mux.HandleFunc("GET /api/v3/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v3/diskspace", s.handleDiskSpace)
	s.mux.HandleFunc("GET /api/v3/system/task", s.handleListTasks)
	s.mux.HandleFunc("GET /api/v3/system/task/{id}", s.handleGetTask)
	s.mux.HandleFunc("GET /api/v3/language", s.handleListLanguages)
	s.mux.HandleFunc("GET /api/v3/language/{id}", s.handleGetLanguage)
	s.mux.HandleFunc("GET /api/v3/parse", s.handleParse)
}

func (s *Server) handleSystemStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hostCfg, err := s.currentHostConfig(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	instanceName := strings.TrimSpace(hostCfg.InstanceName)
	if instanceName == "" {
		instanceName = defaultInstanceName
	}

	startupPath, err := os.Getwd()
	if err != nil || strings.TrimSpace(startupPath) == "" {
		startupPath = s.cfg.DataDir
	}

	_, dockerErr := os.Stat("/.dockerenv")
	isDocker := dockerErr == nil

	nowTS := formatTimeUTC(s.startTime)

	writeJSON(w, http.StatusOK, SystemResource{
		AppName:                "Radarr",
		InstanceName:           instanceName,
		Version:                s.version,
		BuildTime:              nowTS,
		IsDebug:                false,
		IsProduction:           true,
		IsAdmin:                false,
		IsUserInteractive:      false,
		StartupPath:            startupPath,
		AppData:                s.cfg.DataDir,
		OsName:                 runtime.GOOS,
		OsVersion:              runtime.GOARCH,
		IsNetCore:              true,
		IsLinux:                runtime.GOOS == "linux",
		IsOsx:                  runtime.GOOS == "darwin",
		IsWindows:              false,
		IsDocker:               isDocker,
		IsContainerized:        isDocker,
		Mode:                   "console",
		Branch:                 "master",
		DatabaseType:           "sqLite",
		DatabaseVersion:        "3",
		Authentication:         s.CurrentAuthState().Method,
		MigrationVersion:       1,
		URLBase:                s.cfg.URLBase,
		RuntimeVersion:         runtime.Version(),
		RuntimeName:            "go",
		StartTime:              nowTS,
		PackageVersion:         s.version,
		PackageAuthor:          "telecine",
		PackageUpdateMechanism: "builtIn",
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	roots, err := s.store.ReadQueries().ListRootFolders(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	checks := []HealthResource{}
	if len(roots) == 0 {
		checks = append(checks, HealthResource{
			ID:      1,
			Source:  "RootFolderCheck",
			Type:    "warning",
			Message: "No root folders configured",
			WikiURL: "https://wiki.servarr.com/radarr/system#missing-root-folder",
		})
	}

	for _, rf := range roots {
		if !isDirAccessible(rf.Path) {
			checks = append(checks, HealthResource{
				ID:      int64(len(checks) + 1),
				Source:  "RootFolderCheck",
				Type:    "error",
				Message: fmt.Sprintf("Missing or inaccessible root folder: %s", rf.Path),
				WikiURL: "https://wiki.servarr.com/radarr/system#missing-root-folder",
			})
		}
	}

	// Downloads whose client gives no generation are never removed by
	// Telecine (I6); with completed-download removal on, the user should know.
	kept, err := jobs.CountKeptUnknownGeneration(r.Context(), s.store.ReadQueries())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}
	if kept > 0 {
		checks = append(checks, HealthResource{
			ID:     int64(len(checks) + 1),
			Source: "DownloadClientRemovalCheck",
			Type:   "warning",
			Message: fmt.Sprintf("%d imported downloads are kept in their download client: the client gives no way to tell them from a later download with the same ID, so Telecine never removes them. Remove them in the client once they are no longer needed.",
				kept),
		})
	}

	writeJSON(w, http.StatusOK, checks)
}

func isDirAccessible(path string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return false
	}
	info, err := os.Stat(trimmed)
	if err != nil || !info.IsDir() {
		return false
	}
	f, err := os.Open(trimmed)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func (s *Server) handleDiskSpace(w http.ResponseWriter, r *http.Request) {
	roots, err := s.store.ReadQueries().ListRootFolders(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	candidates := make([]string, 0, max(1, len(roots)))
	if len(roots) > 0 {
		for _, rf := range roots {
			candidates = append(candidates, rf.Path)
		}
	} else if strings.TrimSpace(s.cfg.DataDir) != "" {
		candidates = append(candidates, s.cfg.DataDir)
	}

	out := []DiskSpaceResource{}
	seenPaths := make(map[string]struct{}, len(candidates))
	seenDevs := make(map[uint64]struct{}, len(candidates))

	for _, rawPath := range candidates {
		trimmed := strings.TrimSpace(rawPath)
		if trimmed == "" {
			continue
		}
		clean := filepath.Clean(trimmed)
		if abs, aerr := filepath.Abs(clean); aerr == nil {
			clean = abs
		}
		if _, dup := seenPaths[clean]; dup {
			continue
		}
		seenPaths[clean] = struct{}{}

		info, serr := os.Stat(clean)
		if serr != nil {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			dev := uint64(st.Dev) //nolint:unconvert // Dev is int32 on darwin and uint64 on linux/amd64
			if _, dup := seenDevs[dev]; dup {
				continue
			}
			seenDevs[dev] = struct{}{}
		}

		var fs syscall.Statfs_t
		if ferr := syscall.Statfs(clean, &fs); ferr != nil {
			continue
		}
		bsize := uint64(fs.Bsize)
		freeSpace := clampMulUint64ToInt64(fs.Bavail, bsize)
		totalSpace := clampMulUint64ToInt64(fs.Blocks, bsize)

		label := filepath.Base(clean)
		if label == "" || label == "." || label == string(filepath.Separator) {
			label = clean
		}

		out = append(out, DiskSpaceResource{
			ID:         int64(len(out) + 1),
			Path:       clean,
			Label:      label,
			FreeSpace:  freeSpace,
			TotalSpace: totalSpace,
		})
	}

	writeJSON(w, http.StatusOK, out)
}

func clampMulUint64ToInt64(a, b uint64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return int64(a * b)
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	if s.scheduler == nil {
		writeJSON(w, http.StatusOK, []TaskResource{})
		return
	}
	tasks := s.scheduler.ListTasks()
	out := make([]TaskResource, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, taskStatusToResource(t))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, http.StatusNotFound, "Task not found", s.redactor)
		return
	}
	if s.scheduler == nil {
		writeError(w, http.StatusNotFound, "Task not found", s.redactor)
		return
	}
	for _, t := range s.scheduler.ListTasks() {
		if t.ID == id {
			writeJSON(w, http.StatusOK, taskStatusToResource(t))
			return
		}
	}
	writeError(w, http.StatusNotFound, "Task not found", s.redactor)
}

func taskStatusToResource(t scheduler.TaskStatus) TaskResource {
	var dur time.Duration
	if t.LastStartTime != nil && t.LastExecution != nil {
		dur = t.LastExecution.Sub(*t.LastStartTime)
	}
	return TaskResource{
		ID:            t.ID,
		Name:          t.Name,
		TaskName:      t.TaskName,
		Interval:      int(t.Interval / time.Minute),
		LastExecution: formatTimePtrUTC(t.LastExecution),
		LastStartTime: formatTimePtrUTC(t.LastStartTime),
		NextExecution: formatTimeUTC(t.NextExecution),
		LastDuration:  formatTimeSpan(dur),
	}
}

func (s *Server) handleListLanguages(w http.ResponseWriter, r *http.Request) {
	langs := domain.AllLanguages()
	slices.SortFunc(langs, func(a, b domain.Language) int {
		aPos := a.ID > 0
		bPos := b.ID > 0
		if aPos != bPos {
			if !aPos {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name, b.Name)
	})
	out := make([]LanguageResource, 0, len(langs))
	for _, l := range langs {
		out = append(out, languageToResource(l))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetLanguage(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.PathValue("id"))
	id, err := strconv.Atoi(raw)
	if err != nil {
		writeError(w, http.StatusNotFound, "Language not found", s.redactor)
		return
	}
	lang, ok := domain.LanguageByID(id)
	if !ok {
		writeError(w, http.StatusNotFound, "Language not found", s.redactor)
		return
	}
	writeJSON(w, http.StatusOK, languageToResource(lang))
}

func languageToResource(l domain.Language) LanguageResource {
	return LanguageResource{
		ID:        l.ID,
		Name:      l.Name,
		NameLower: strings.ToLower(l.Name),
	}
}

func (s *Server) handleParse(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	title := r.URL.Query().Get("title")
	if strings.TrimSpace(title) == "" {
		writeJSON(w, http.StatusOK, ParseResource{
			Title:         title,
			Languages:     []LanguageDTO{},
			CustomFormats: []CustomFormatResource{},
		})
		return
	}

	parsed := parser.ParseMovieTitle(title)
	if parsed == nil {
		writeJSON(w, http.StatusOK, ParseResource{
			Title:         title,
			Languages:     []LanguageDTO{},
			CustomFormats: []CustomFormatResource{},
		})
		return
	}

	parsedRes := parsedMovieInfoToResource(*parsed)
	res := ParseResource{
		Title:           title,
		ParsedMovieInfo: &parsedRes,
		Languages:       languagesToDTO(parsed.Languages),
		CustomFormats:   []CustomFormatResource{},
	}

	if s.library != nil {
		movies, err := s.library.ListMovies(ctx)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
			return
		}
		if matched := matchParsedMovie(*parsed, movies); matched != nil {
			allCFs, cfErr := s.loadCustomFormats(ctx)
			if cfErr != nil {
				writeError(w, http.StatusInternalServerError, cfErr.Error(), s.redactor)
				return
			}
			qp, qpErr := s.loadQualityProfileByID(ctx, matched.QualityProfileID)
			if qpErr != nil {
				writeError(w, http.StatusInternalServerError, qpErr.Error(), s.redactor)
				return
			}

			var mf *domain.MovieFile
			if matched.HasFile() {
				if row, merr := s.store.ReadQueries().GetMovieFileByMovieID(ctx, matched.ID); merr == nil {
					if loaded, cerr := movieFileFromSQLCRow(row); cerr == nil {
						mf = &loaded
					}
				}
			}

			var fileCFs []domain.CustomFormat
			var fileCFScore int
			if mf != nil && len(allCFs) > 0 {
				if calc, cerr := customformat.Calculate(allCFs, customformat.NewInputFromMovieFile(*matched, *mf)); cerr == nil {
					fileCFs = calc
					fileCFScore = customformat.Score(qp, calc)
				}
			}
			mRes := movieToResource(*matched, mf, fileCFs, fileCFScore, false, s.nowFn())
			res.Movie = &mRes

			if len(allCFs) > 0 {
				input := customformat.NewInputFromRelease(*matched, *parsed, domain.ReleaseInfo{Title: title})
				matchedCFs, cerr := customformat.Calculate(allCFs, input)
				if cerr != nil {
					writeError(w, http.StatusInternalServerError, cerr.Error(), s.redactor)
					return
				}
				cfResources := make([]CustomFormatResource, 0, len(matchedCFs))
				for _, cf := range matchedCFs {
					cfResources = append(cfResources, customFormatToResource(cf))
				}
				res.CustomFormats = cfResources
				res.CustomFormatScore = customformat.Score(qp, matchedCFs)
			}

			if len(parsed.Languages) == 0 && matched.OriginalLanguage.ID != 0 {
				res.Languages = languagesToDTO([]domain.Language{matched.OriginalLanguage})
			}
		}
	}

	writeJSON(w, http.StatusOK, res)
}

func parsedMovieInfoToResource(p domain.ParsedMovieInfo) ParsedMovieInfoResource {
	titles := make([]string, len(p.MovieTitles))
	copy(titles, p.MovieTitles)
	qm := qualityModelToResource(p.Quality)
	primary := p.PrimaryMovieTitle()
	return ParsedMovieInfoResource{
		MovieTitles:        titles,
		OriginalTitle:      p.OriginalTitle,
		ReleaseTitle:       p.ReleaseTitle,
		SimpleReleaseTitle: p.SimpleReleaseTitle,
		Quality:            &qm,
		Languages:          languagesToDTO(p.Languages),
		ReleaseGroup:       p.ReleaseGroup,
		ReleaseHash:        p.ReleaseHash,
		Edition:            p.Edition,
		Year:               p.Year,
		IMDbID:             p.IMDbID,
		TMDBID:             p.TMDBID,
		HardcodedSubs:      p.HardcodedSubs,
		MovieTitle:         primary,
		PrimaryMovieTitle:  primary,
	}
}

func matchParsedMovie(parsed domain.ParsedMovieInfo, movies []domain.Movie) *domain.Movie {
	if len(movies) == 0 {
		return nil
	}
	imdbID := parser.NormalizeImdbID(parsed.IMDbID)
	for i := range movies {
		m := movies[i]
		if parsed.TMDBID > 0 && m.TMDBID == parsed.TMDBID {
			return &m
		}
		if imdbID != "" && m.IMDbID != "" && strings.EqualFold(imdbID, parser.NormalizeImdbID(m.IMDbID)) {
			return &m
		}
	}
	for i := range movies {
		m := movies[i]
		if parsedMovieMatchesTitleAndYear(m, parsed) {
			return &m
		}
	}
	return nil
}

func parsedMovieMatchesTitleAndYear(m domain.Movie, parsed domain.ParsedMovieInfo) bool {
	if parsed.Year > 0 && m.Year > 0 {
		diff := parsed.Year - m.Year
		secMatch := false
		if m.SecondaryYear != nil {
			secDiff := parsed.Year - *m.SecondaryYear
			secMatch = secDiff >= -1 && secDiff <= 1
		}
		if (diff < -1 || diff > 1) && !secMatch {
			return false
		}
	}

	targets := make([]string, 0, 3+len(m.AlternateTitles)*2)
	addTarget := func(t string) {
		if norm := parser.NormalizeTitle(t); norm != "" {
			targets = append(targets, norm)
		}
	}
	addTarget(m.Title)
	addTarget(m.OriginalTitle)
	addTarget(m.CleanTitle)
	for _, at := range m.AlternateTitles {
		addTarget(at.Title)
		addTarget(at.CleanTitle)
	}

	for _, pt := range parsed.MovieTitles {
		if norm := parser.NormalizeTitle(pt); norm != "" && slices.Contains(targets, norm) {
			return true
		}
	}
	return false
}

func (s *Server) loadCustomFormats(ctx context.Context) ([]domain.CustomFormat, error) {
	rows, err := s.store.ReadQueries().ListCustomFormatsByMediaType(ctx, string(domain.MediaTypeMovie))
	if err != nil {
		return nil, fmt.Errorf("list custom formats: %w", err)
	}
	out := make([]domain.CustomFormat, 0, len(rows))
	for _, r := range rows {
		var specs []domain.CustomFormatSpecification
		if strings.TrimSpace(r.SpecificationsJson) != "" {
			if uerr := json.Unmarshal([]byte(r.SpecificationsJson), &specs); uerr != nil {
				return nil, fmt.Errorf("unmarshal custom format %d specs: %w", r.ID, uerr)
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

func (s *Server) loadQualityProfileByID(ctx context.Context, id int64) (domain.QualityProfile, error) {
	if id <= 0 {
		return domain.QualityProfile{}, nil
	}
	r, err := s.store.ReadQueries().GetQualityProfile(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.QualityProfile{}, nil
		}
		return domain.QualityProfile{}, fmt.Errorf("get quality profile %d: %w", id, err)
	}
	var items []domain.QualityProfileItem
	if strings.TrimSpace(r.ItemsJson) != "" {
		if uerr := json.Unmarshal([]byte(r.ItemsJson), &items); uerr != nil {
			return domain.QualityProfile{}, fmt.Errorf("unmarshal quality profile %d items: %w", r.ID, uerr)
		}
	}
	var formatItems []domain.ProfileFormatItem
	if strings.TrimSpace(r.FormatItemsJson) != "" {
		if uerr := json.Unmarshal([]byte(r.FormatItemsJson), &formatItems); uerr != nil {
			return domain.QualityProfile{}, fmt.Errorf("unmarshal quality profile %d format_items: %w", r.ID, uerr)
		}
	}
	lang, ok := domain.LanguageByID(int(r.LanguageID))
	if !ok {
		lang = domain.LanguageAny
	}
	return domain.QualityProfile{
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
	}, nil
}
