package crashtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/invariants"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// release is one download: its client id, title, generation and the content
// of its video files.
type release struct {
	id      string
	title   string
	addedAt time.Duration // relative to World.Now
	videos  map[string]string
	extras  map[string]string
}

func (r release) dir(w *World) string { return filepath.Join(w.Downloads, r.title) }

func (r release) write(w *World) error {
	for name, content := range r.videos {
		if err := w.WriteFile(filepath.Join(r.dir(w), name), content); err != nil {
			return err
		}
	}
	for name, content := range r.extras {
		if err := w.WriteFile(filepath.Join(r.dir(w), name), content); err != nil {
			return err
		}
	}
	return nil
}

// offer writes the release's files and makes the client report it. A
// stopped torrent may be moved and removed; a seeding one neither.
func (r release) offer(w *World, category string, stopped bool) error {
	if err := r.write(w); err != nil {
		return err
	}
	w.Client.SetItems(w.CompletedItem(r.id, r.title, r.dir(w), w.Now.Add(r.addedAt), category, stopped))
	return nil
}

func (r release) keepers() []invariants.Keeper {
	var out []invariants.Keeper
	for name, content := range r.videos {
		out = append(out, invariants.Keeper{Name: r.title + "/" + name, SHA256: ContentSum(content)})
	}
	return out
}

// supersedes marks every video of old as replaceable by the matching video of r.
func (r release) supersedes(old release) []invariants.Keeper {
	var out []invariants.Keeper
	for name, content := range old.videos {
		next := ""
		for newName, newContent := range r.videos {
			if episodeTag(newName) == episodeTag(name) {
				next = ContentSum(newContent)
			}
		}
		out = append(out, invariants.Keeper{Name: old.title + "/" + name, SHA256: ContentSum(content), SupersededBy: next})
	}
	return out
}

func episodeTag(name string) string {
	if i := strings.Index(name, ".S01E"); i >= 0 {
		return name[i+1 : i+7]
	}
	return "movie"
}

func movieRelease(id, title string, addedAt time.Duration) release {
	return release{id: id, title: title, addedAt: addedAt, videos: map[string]string{title + ".mkv": "video of " + title}}
}

func episodeRelease(id, title string, addedAt time.Duration, episodes ...int) release {
	r := release{id: id, title: title, addedAt: addedAt, videos: map[string]string{}}
	for _, ep := range episodes {
		name := strings.Replace(title, ".S01.", fmt.Sprintf(".S01E%02d.", ep), 1)
		r.videos[name+".mkv"] = "video of " + name
	}
	return r
}

var (
	arrival720      = movieRelease("ARRIVAL720", "Arrival.2016.720p.WEB-DL.x264-OLD", -3*time.Hour)
	arrival1080     = movieRelease("ARRIVAL1080", "Arrival.2016.1080p.WEB-DL.x264-GRP", -time.Hour)
	arrivalReused   = movieRelease("ARRIVAL1080", "Arrival.2016.1080p.BluRay.x264-NEW", -30*time.Minute)
	severance720    = episodeRelease("SEV720", "Severance.S01.720p.WEB-DL.x264-OLD", -3*time.Hour, 1)
	severance1080   = episodeRelease("SEV1080", "Severance.S01.1080p.WEB-DL.x264-GRP", -time.Hour, 1)
	severanceReused = episodeRelease("SEV1080", "Severance.S01.1080p.BluRay.x264-NEW", -30*time.Minute, 1)
	andorPack       = episodeRelease("ANDORPACK", "Andor.S01.1080p.WEB-DL.x264-PACK", -time.Hour, 1, 2, 3)
	// severanceExtra holds E02 beside the E01 its grab is for.
	severanceExtra = episodeRelease("SEVEXTRA", "Severance.S01.1080p.WEB-DL.x264-EXTRA", -time.Hour, 1, 2)
)

func addArrival(ctx context.Context, w *World) (sqlc.Movie, error) {
	return w.AddMovie(ctx, "Arrival", 2016, 329865)
}

func addSeries(ctx context.Context, w *World, title string, tvdbID, episodes int, grabs ...release) (sqlc.Series, error) {
	series, _, err := w.AddSeries(ctx, title, tvdbID, episodes)
	if err != nil {
		return series, err
	}
	for _, r := range grabs {
		if err := recordGrab(ctx, w, w.Now.Add(-2*time.Hour), series.ID, r); err != nil {
			return series, err
		}
	}
	return series, nil
}

// recordGrab records, at date, the grab of r for the episodes it contains.
func recordGrab(ctx context.Context, w *World, date time.Time, seriesID int64, r release) error {
	eps, err := w.Store.ReadQueries().ListEpisodesBySeries(ctx, seriesID)
	if err != nil {
		return err
	}
	var ids []int64
	for name := range r.videos {
		for _, ep := range eps {
			if episodeTag(name) == fmt.Sprintf("S01E%02d", ep.EpisodeNumber) {
				ids = append(ids, ep.ID)
			}
		}
	}
	return w.RecordTVGrab(ctx, date, seriesID, r.id, r.title, ids...)
}

func poll(ctx context.Context, svc *scheduler.Service) error {
	res, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		return err
	}
	if res.Failed > 0 {
		return fmt.Errorf("poll failed: %+v", res)
	}
	return nil
}

// pollImports polls and requires the offered download to import.
func pollImports(ctx context.Context, svc *scheduler.Service) error {
	res, err := svc.RefreshMonitoredDownloads(ctx)
	if err != nil {
		return err
	}
	if res.Imported != 1 {
		return fmt.Errorf("poll = %+v, want one import", res)
	}
	return nil
}

func runPoll(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) }

func hardlinks(on bool) func(*World, *importer.Config) {
	return func(_ *World, cfg *importer.Config) { cfg.HardlinkEnabled = on }
}

func recycleBin(w *World, cfg *importer.Config) { cfg.RecycleBinPath = w.RecycleBin }

// storeRecycleBin saves the world's recycle bin in the media management
// setting, where serving reads it both for imports and at startup.
func storeRecycleBin(ctx context.Context, w *World) error {
	raw, err := json.Marshal(map[string]string{"recycleBinPath": w.RecycleBin})
	if err != nil {
		return err
	}
	_, err = w.Store.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "mediamanagement",
		ValueJson: string(raw),
		UpdatedAt: w.Now.Format(time.RFC3339),
	})
	return err
}

// crossDevice makes every link and rename out of the download directory fail
// with EXDEV, as when downloads and the library are separate file systems.
func crossDevice(w *World, cfg *importer.Config) {
	cfg.HardlinkEnabled = false
	cfg.FS = hookfs.CrossDevice(w.Downloads, nil)
	w.SameFilesystem = func(a, b string) (bool, error) {
		return hookfs.Under(a, w.Downloads) == hookfs.Under(b, w.Downloads), nil
	}
}

// offerMovie seeds Arrival and offers r.
func offerMovie(r release, movable bool) func(context.Context, *World) error {
	return func(ctx context.Context, w *World) error {
		if _, err := addArrival(ctx, w); err != nil {
			return err
		}
		return r.offer(w, "movies", movable)
	}
}

// importFirst imports old without counting abort points, then offers next.
// generationGap separates the two generations of a two-release scenario: the
// second release completes after the first one was imported.
const generationGap = 2 * time.Hour

func importFirst(old, next release, category string) func(context.Context, *World, *scheduler.Service) error {
	return importFirstThen(old, next, category, nil)
}

// importFirstThen imports old, moves the clock on by generationGap, runs
// between, then offers next, whose completion (Now plus its addedAt) falls
// after old's import.
func importFirstThen(old, next release, category string, between func(context.Context, *World) error) func(context.Context, *World, *scheduler.Service) error {
	return func(ctx context.Context, w *World, svc *scheduler.Service) error {
		movable := w.Client.Protocol() == domain.ProtocolUsenet
		if err := old.offer(w, category, movable); err != nil {
			return err
		}
		if err := pollImports(ctx, svc); err != nil {
			return fmt.Errorf("import %s: %w", old.title, err)
		}
		imported := w.Now
		w.Now = w.Now.Add(generationGap)
		if completed := w.Now.Add(next.addedAt); !completed.After(imported) {
			return fmt.Errorf("%s completes at %s, not after %s was imported at %s", next.title, completed, old.title, imported)
		}
		if between != nil {
			if err := between(ctx, w); err != nil {
				return err
			}
		}
		return next.offer(w, category, movable)
	}
}

// seedSecondMovieRoot adds a second movie root folder, movies-4k, and
// catalogues Arrival.
func seedSecondMovieRoot(ctx context.Context, w *World) error {
	root := filepath.Join(w.Dir, "movies-4k")
	if err := os.MkdirAll(root, 0o750); err != nil {
		return err
	}
	now := w.Now.Format(time.RFC3339Nano)
	if _, err := w.Store.WriteQueries().CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path: root, Accessible: 1, MediaType: string(domain.MediaTypeMovie), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		return err
	}
	_, err := addArrival(ctx, w)
	return err
}

// arrivalNotes is a file in a subfolder of Arrival's folder that the catalog
// does not know, which a folder move must carry along.
const arrivalNotes = "extras/notes.txt"

// importArrival imports Arrival and adds arrivalNotes to its folder.
func importArrival(ctx context.Context, w *World, svc *scheduler.Service) error {
	if err := arrival1080.offer(w, "movies", false); err != nil {
		return err
	}
	if err := pollImports(ctx, svc); err != nil {
		return err
	}
	notes := filepath.Join(w.Movies, "Arrival (2016)", arrivalNotes)
	if err := os.MkdirAll(filepath.Dir(notes), 0o750); err != nil {
		return err
	}
	return os.WriteFile(notes, []byte("notes"), 0o640)
}

// moveArrivalTo4K moves Arrival's folder to the movies-4k root folder, as
// the movie editor does with moveFiles.
func moveArrivalTo4K(ctx context.Context, w *World, _ *scheduler.Service) error {
	lib, err := library.NewService(library.ServiceConfig{Store: w.Store, FS: w.FS, Now: w.clock})
	if err != nil {
		return err
	}
	cur, err := lib.GetMovie(ctx, 1)
	if err != nil {
		return err
	}
	old, next := cur.Path, *cur
	next.RootFolderPath = filepath.Join(w.Dir, "movies-4k")
	next.Path = filepath.Join(next.RootFolderPath, filepath.Base(old))
	_, err = lib.UpdateMovieWithMove(ctx, next, library.MovieUpdateOptions{ExpectedOldPath: &old, MoveFiles: true})
	return err
}

// deleteArrivalFile deletes Arrival's catalogued file, as the movie file
// endpoint does.
func deleteArrivalFile(ctx context.Context, w *World, _ *scheduler.Service) error {
	lib, err := library.NewService(library.ServiceConfig{Store: w.Store, FS: w.FS, Now: w.clock})
	if err != nil {
		return err
	}
	var id int64
	if err := w.Store.ReaderDB().QueryRowContext(ctx, `SELECT id FROM movie_files WHERE movie_id = 1`).Scan(&id); err != nil {
		return err
	}
	return lib.DeleteMovieFile(ctx, id)
}

// deleteArrival deletes Arrival and its folder, as the movie delete with
// deleteFiles does.
func deleteArrival(ctx context.Context, w *World, _ *scheduler.Service) error {
	lib, err := library.NewService(library.ServiceConfig{Store: w.Store, FS: w.FS, Now: w.clock})
	if err != nil {
		return err
	}
	return lib.DeleteMovie(ctx, 1, library.DeleteOptions{DeleteFiles: true})
}

// deleteSeverance deletes Severance and its folder, as the series delete
// with deleteFiles does.
func deleteSeverance(ctx context.Context, w *World, _ *scheduler.Service) error {
	var id int64
	if err := w.Store.ReaderDB().QueryRowContext(ctx, `SELECT id FROM series WHERE title = 'Severance'`).Scan(&id); err != nil {
		return err
	}
	lib := library.NewSeriesService(w.Store, nil, library.WithSeriesClock(w.clock), library.WithSeriesFS(w.FS))
	return lib.Delete(ctx, id, true)
}

func arrivalFolderFiles() map[string]string {
	files := map[string]string{arrivalNotes: "notes"}
	for name, content := range arrival1080.videos {
		files[name] = content
	}
	return files
}

// severanceNotes is a file in a subfolder of Severance's folder that the
// catalog does not know, which a folder delete must keep in the library
// or the bin.
const severanceNotes = "extras/notes.txt"

func severanceFolderFiles() map[string]string {
	files := map[string]string{severanceNotes: "notes"}
	for _, rel := range severanceVideos() {
		files[rel] = severance1080.videos[filepath.Base(rel)]
	}
	return files
}

// severanceVideos are severance1080's videos relative to the series folder.
func severanceVideos() []string {
	var out []string
	for name := range severance1080.videos {
		out = append(out, filepath.Join("Season 1", name))
	}
	return out
}

// seedFirstUseRecycleBin seeds Arrival with a recycle bin configured but
// not created yet.
func seedFirstUseRecycleBin(ctx context.Context, w *World) error {
	if _, err := addArrival(ctx, w); err != nil {
		return err
	}
	if err := os.Remove(w.RecycleBin); err != nil {
		return err
	}
	return storeRecycleBin(ctx, w)
}

// catalogKeptItsOutcome reports a recovery that changed the catalog: it
// must finish or undo an operation on the side of its catalog commit the
// crash left it, never move it across.
func catalogKeptItsOutcome(ctx context.Context, w *World, st *store.Store) ([]Problem, error) {
	now, err := cataloguedPaths(ctx, st)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(now, w.CatalogBeforeRecovery) {
		return []Problem{{"catalog across recovery", fmt.Sprintf("recovery changed the catalog from %v to %v", w.CatalogBeforeRecovery, now)}}, nil
	}
	return nil, nil
}

// notInBin reports every file below the recycle bin that holds content.
// A file it cannot read fails the check: it may be such a copy.
func notInBin(w *World, name, content string) ([]Problem, error) {
	if _, err := os.Lstat(w.RecycleBin); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var problems []Problem
	err := filepath.WalkDir(w.RecycleBin, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if string(b) == content {
			problems = append(problems, Problem{name, fmt.Sprintf("in the recycle bin at %q although the delete did not happen", path)})
		}
		return nil
	})
	return problems, err
}

// stillCatalogued is, for a delete the crash left before its commit, the
// file rows of the parent: each video still has its row at its path, and
// for a series the episode its name says, and only that one, still links
// to it, and no other episode links to a file.
func stillCatalogued(ctx context.Context, st *store.Store, table string, paths []string) ([]Problem, error) {
	var problems []Problem
	for _, p := range paths {
		if table == "series" {
			linked, err := linkedEpisodes(ctx, st, `SELECT e.season_number, e.episode_number FROM episode_files f JOIN episodes e ON e.episode_file_id = f.id WHERE f.path = ? ORDER BY 1, 2`, p)
			if err != nil {
				return nil, err
			}
			want := episodeNumbers.FindString(filepath.Base(p))
			if len(linked) != 1 || !strings.EqualFold(linked[0], want) {
				problems = append(problems, Problem{filepath.Base(p), fmt.Sprintf("episodes %v link to it while the parent is still catalogued, want %s alone", linked, want)})
			}
			continue
		}
		var n int
		if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM movie_files WHERE path = ?`, p).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			problems = append(problems, Problem{filepath.Base(p), "its file row is gone while the parent is still catalogued"})
		}
	}
	if table == "series" {
		linked, err := linkedEpisodes(ctx, st, `SELECT season_number, episode_number FROM episodes WHERE episode_file_id IS NOT NULL ORDER BY 1, 2`)
		if err != nil {
			return nil, err
		}
		if len(linked) != len(paths) {
			problems = append(problems, Problem{table, fmt.Sprintf("episodes %v link to files, want only the %d of the catalogued videos", linked, len(paths))})
		}
	}
	return problems, nil
}

// episodeNumbers finds the season and episode in a video's name.
var episodeNumbers = regexp.MustCompile(`(?i)S\d+E\d+`)

// linkedEpisodes runs a query of season and episode numbers and spells
// each as S01E01.
func linkedEpisodes(ctx context.Context, st *store.Store, query string, args ...any) ([]string, error) {
	rows, err := st.ReaderDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var season, episode int
		if err := rows.Scan(&season, &episode); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("S%02dE%02d", season, episode))
	}
	return out, rows.Err()
}

// parentBeforeRecoveryFile records whether the crashed process left a
// folder delete's parent row catalogued, read before recovery could
// change it.
const parentBeforeRecoveryFile = "parent-before-recovery"

// folderInPlaceWhileCatalogued is a BeforeRecovery check of the folder
// deletes: the crashed process committed the parent row and its videos'
// file rows together, and while it left the parent catalogued no file of
// its folder has moved, so nothing catalogued was ever missing. It records
// whether the parent was catalogued, for deletedFolder.
func folderInPlaceWhileCatalogued(table string, root func(*World) string, folder string, files map[string]string, videos ...string) func(context.Context, *World, *store.Store, *Step) ([]Problem, error) {
	return func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
		var n int
		if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(w.Dir, parentBeforeRecoveryFile), []byte(strconv.FormatBool(n > 0)), 0o600); err != nil {
			return nil, err
		}
		var paths []string
		for _, v := range videos {
			paths = append(paths, filepath.Join(root(w), folder, v))
		}
		if n == 0 {
			var problems []Problem
			for _, p := range paths {
				if slices.Contains(w.CatalogBeforeRecovery, p) {
					problems = append(problems, Problem{filepath.Base(p), "its file row outlived the parent's in the delete's commit"})
				}
			}
			return problems, nil
		}
		problems, err := stillCatalogued(ctx, st, table, paths)
		if err != nil {
			return nil, err
		}
		for rel, want := range files {
			if b, err := os.ReadFile(filepath.Join(root(w), folder, rel)); err != nil || string(b) != want {
				problems = append(problems, Problem{rel, fmt.Sprintf("moved before the delete's catalog commit: %v", err)})
			}
		}
		return problems, nil
	}
}

// deletedFolder is the postcondition of the folder deletes with a recycle
// bin. After every recovery the delete either happened or did not, on the
// side of its commit the crash left it: the table still holds the one row
// with every file of folder below root, its videos still catalogued and
// nothing in the bin, or the row is gone, the folder too, and every file
// is in the recycle bin at its path below root. A completed run must have
// deleted.
func deletedFolder(table string, root func(*World) string, folder string, files map[string]string, videos ...string) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		problems, err := catalogKeptItsOutcome(ctx, w, st)
		if err != nil {
			return nil, err
		}
		var n int
		if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
			return nil, err
		}
		before, err := os.ReadFile(filepath.Join(w.Dir, parentBeforeRecoveryFile))
		if err != nil {
			return nil, err
		}
		if string(before) != strconv.FormatBool(n > 0) {
			problems = append(problems, Problem{table, fmt.Sprintf("recovery changed whether the parent is catalogued: before %s, after %t", before, n > 0)})
		}
		if n > 0 {
			if crashedAt == nil {
				return append(problems, Problem{table, "the row is still catalogued after the delete"}), nil
			}
			for rel, want := range files {
				if b, err := os.ReadFile(filepath.Join(root(w), folder, rel)); err != nil || string(b) != want {
					problems = append(problems, Problem{rel, fmt.Sprintf("left the library while the row is still catalogued: %v", err)})
				}
				if _, err := os.Lstat(filepath.Join(w.RecycleBin, folder, rel)); !errors.Is(err, fs.ErrNotExist) {
					problems = append(problems, Problem{rel, fmt.Sprintf("in the recycle bin while the row is still catalogued: %v", err)})
				}
				// Under any name the bin might have given it, too.
				inBin, err := notInBin(w, rel, want)
				if err != nil {
					return nil, err
				}
				problems = append(problems, inBin...)
			}
			var paths []string
			for _, v := range videos {
				paths = append(paths, filepath.Join(root(w), folder, v))
			}
			rows, err := stillCatalogued(ctx, st, table, paths)
			return append(problems, rows...), err
		}
		if _, err := os.Lstat(filepath.Join(root(w), folder)); !errors.Is(err, fs.ErrNotExist) {
			problems = append(problems, Problem{folder, fmt.Sprintf("still in the library after the row was deleted: %v", err)})
		}
		for rel, want := range files {
			if b, err := os.ReadFile(filepath.Join(w.RecycleBin, folder, rel)); err != nil || string(b) != want {
				problems = append(problems, Problem{rel, fmt.Sprintf("not in the recycle bin after the row was deleted: %v", err)})
			}
		}
		return problems, nil
	}
}

// deletedFile is the postcondition of the movie file deletes. After every
// recovery the delete either happened or did not, on the side of its commit
// the crash left it: the movie keeps its file row and its folder the video,
// with nothing in the recycle bin, or the row is gone and so is the video,
// which is in the recycle bin when recycle is set, and the journal recorded
// the removal done. Either way the rest of the folder and the seeding
// download are untouched. A completed run must have deleted.
func deletedFile(r release, recycle bool) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		problems, err := catalogKeptItsOutcome(ctx, w, st)
		if err != nil {
			return nil, err
		}
		// Deleting a file never deletes its movie, committed or not: with
		// the movie gone, its file rows cascade and look deleted.
		var movies int
		if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM movies WHERE id = 1`).Scan(&movies); err != nil {
			return nil, err
		}
		if movies != 1 {
			problems = append(problems, Problem{"movies", "Arrival is gone after deleting its file"})
		}
		var n int
		if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM movie_files WHERE movie_id = 1`).Scan(&n); err != nil {
			return nil, err
		}
		deleted := n == 0
		if crashedAt == nil && !deleted {
			return append(problems, Problem{"movie_files", fmt.Sprintf("%d rows left after the delete", n)}), nil
		}
		if deleted {
			var done int
			if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM file_ops
				WHERE media_type = 'movie' AND media_id = 1 AND kind = 'remove' AND status = 'done'`).Scan(&done); err != nil {
				return nil, err
			}
			if done == 0 {
				problems = append(problems, Problem{"movie_files", "the row is gone but the journal has no finished removal"})
			}
		}
		if b, err := os.ReadFile(filepath.Join(w.Movies, "Arrival (2016)", arrivalNotes)); err != nil || string(b) != "notes" {
			problems = append(problems, Problem{arrivalNotes, fmt.Sprintf("the movie's other file changed: %v", err)})
		}
		for name, content := range r.videos {
			if b, err := os.ReadFile(filepath.Join(r.dir(w), name)); err != nil || string(b) != content {
				problems = append(problems, Problem{"download " + name, fmt.Sprintf("the seeding download lost its file: %v", err)})
			}
			rel := filepath.Join("Arrival (2016)", name)
			b, err := os.ReadFile(filepath.Join(w.Movies, rel))
			switch {
			case !deleted && string(b) != content:
				problems = append(problems, Problem{name, fmt.Sprintf("catalogued but not in the library: %v", err)})
			case deleted && !errors.Is(err, fs.ErrNotExist):
				problems = append(problems, Problem{name, fmt.Sprintf("still in the library after the delete: %v", err)})
			}
			if !recycle {
				continue
			}
			if !deleted {
				// Nothing, whole or partial, at its place in the bin, nor
				// a full copy under another name.
				if _, err := os.Lstat(filepath.Join(w.RecycleBin, rel)); !errors.Is(err, fs.ErrNotExist) {
					problems = append(problems, Problem{name, fmt.Sprintf("in the recycle bin while still catalogued: %v", err)})
				}
				stray, err := notInBin(w, name, content)
				if err != nil {
					return nil, err
				}
				problems = append(problems, stray...)
				continue
			}
			if b, err := os.ReadFile(filepath.Join(w.RecycleBin, rel)); string(b) != content {
				problems = append(problems, Problem{name, fmt.Sprintf("deleted but not in the recycle bin: %v", err)})
			}
		}
		return problems, nil
	}
}

// retiredOnceReplaced is the postcondition of an upgrade that retires old:
// once next is catalogued, after any crash too, old's library file is gone.
func retiredOnceReplaced(old, next release) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
		catalogued, err := catalogContents(ctx, st)
		if err != nil {
			return nil, err
		}
		var problems []Problem
		for _, content := range next.videos {
			if _, ok := catalogued[ContentSum(content)]; !ok {
				return nil, nil
			}
		}
		for name := range old.videos {
			if _, err := os.Lstat(filepath.Join(w.Movies, "Arrival (2016)", name)); !errors.Is(err, fs.ErrNotExist) {
				problems = append(problems, Problem{"retired " + name, fmt.Sprintf("still in the library after its replacement was catalogued: %v", err)})
			}
		}
		return problems, nil
	}
}

// importedWithItsJob is a BeforeRecovery check: the catalog row an import
// commits and its job's move to imported are one commit, so whenever the
// crashed process left r's file catalogued its job is imported or beyond.
func importedWithItsJob(r release) func(context.Context, *World, *store.Store, *Step) ([]Problem, error) {
	return func(ctx context.Context, _ *World, st *store.Store, _ *Step) ([]Problem, error) {
		var files int
		if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM movie_files WHERE movie_id = 1`).Scan(&files); err != nil {
			return nil, err
		}
		if files == 0 {
			return nil, nil
		}
		var state string
		err := st.ReaderDB().QueryRowContext(ctx, `SELECT state FROM download_jobs WHERE download_id = ? ORDER BY id DESC LIMIT 1`, strings.ToUpper(r.id)).Scan(&state)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if !slices.Contains([]string{"imported", "removal_authorised", "removed"}, state) {
			return []Problem{{"job of " + r.id, fmt.Sprintf("the movie file is catalogued but the job is %q", state)}}, nil
		}
		return nil, nil
	}
}

// displacedSubtitle is where tv/upgrade-with-sidecars leaves an old subtitle
// that the upgrade's own subtitle replaces, relative to the TV root.
var displacedSubtitle = filepath.Join("Severance", "Season 1", "Severance.S01E01.1080p.WEB-DL.x264-GRP.en.srt")

const displacedSubtitleContent = "old subtitle at the new destination"

// displacedSubtitleRestored: while old's video is still the catalogued one
// after a crash, the upgrade did not commit, and the subtitle it would
// have replaced is back at its place with its bytes.
func displacedSubtitleRestored(old release) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		if crashedAt == nil {
			return nil, nil
		}
		catalogued, err := catalogContents(ctx, st)
		if err != nil {
			return nil, err
		}
		for _, content := range old.videos {
			if _, ok := catalogued[ContentSum(content)]; !ok {
				return nil, nil
			}
		}
		if b, err := os.ReadFile(filepath.Join(w.TV, displacedSubtitle)); err != nil || string(b) != displacedSubtitleContent {
			return []Problem{{"displaced subtitle", fmt.Sprintf("not restored after the upgrade rolled back: %q, %v", b, err)}}, nil
		}
		return nil, nil
	}
}

// oneReleaseCatalogued checks that a crashed upgrade from old to next
// left exactly one of them catalogued, on the side of its commit the crash
// left it: never neither, never both.
func oneReleaseCatalogued(old, next release) verifyFunc {
	return func(ctx context.Context, _ *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		if crashedAt == nil {
			return nil, nil
		}
		catalogued, err := catalogContents(ctx, st)
		if err != nil {
			return nil, err
		}
		whole := func(r release) bool {
			for _, content := range r.videos {
				if _, ok := catalogued[ContentSum(content)]; !ok {
					return false
				}
			}
			return true
		}
		if whole(old) == whole(next) {
			return []Problem{{"upgrade", fmt.Sprintf("old %s catalogued %t and new %s catalogued %t, want exactly one", old.title, whole(old), next.title, whole(next))}}, nil
		}
		return nil, nil
	}
}

// baselineTracksEpisodes checks the queue pollAndSnapshotQueue saved, the
// baseline a restart is compared with: its one TV item tracks exactly the
// seeded season 1 episodes numbered. A crash before it was saved has none.
func baselineTracksEpisodes(numbers ...int64) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
		before, err := readQueue(w, queueBeforeFile)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var want []float64
		for _, n := range numbers {
			var id int64
			if err := st.ReaderDB().QueryRowContext(ctx, `SELECT id FROM episodes WHERE season_number = 1 AND episode_number = ?`, n).Scan(&id); err != nil {
				return nil, fmt.Errorf("episode %d: %w", n, err)
			}
			want = append(want, float64(id))
		}
		slices.Sort(want)
		if len(before.TVEpisodes) != 1 {
			return []Problem{{"queue before the restart", fmt.Sprintf("TV items %v, want one", before.TVEpisodes)}}, nil
		}
		raw, _ := before.TVEpisodes[0]["episodeIds"].([]any)
		var got []float64
		for _, v := range raw {
			f, _ := v.(float64)
			got = append(got, f)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			return []Problem{{"queue before the restart", fmt.Sprintf("the pack tracks episodes %v, want %v", got, want)}}, nil
		}
		return nil, nil
	}
}

// deletedEpisodeFile is the postcondition of the episode file delete into
// the bin: the series and its episode stay; the file row, the episode's
// link and the video in the library, or none of them and the video in the
// bin. A completed run must have deleted.
func deletedEpisodeFile(r release) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		problems, err := catalogKeptItsOutcome(ctx, w, st)
		if err != nil {
			return nil, err
		}
		links, deleted, err := episodeFileLinks(ctx, st)
		if err != nil {
			return nil, err
		}
		problems = append(problems, links...)
		if crashedAt == nil && !deleted {
			return append(problems, Problem{"episode file delete", "the file row is still there after the delete"}), nil
		}
		for name, content := range r.videos {
			lib, lerr := os.ReadFile(filepath.Join(w.TV, "Severance", "Season 1", name))
			bin, berr := os.ReadFile(filepath.Join(w.RecycleBin, "Severance", "Season 1", name))
			switch {
			case !deleted && (lerr != nil || string(lib) != content):
				problems = append(problems, Problem{name, fmt.Sprintf("catalogued but not in the library: %v", lerr)})
			case !deleted && !errors.Is(berr, fs.ErrNotExist):
				problems = append(problems, Problem{name, fmt.Sprintf("in the bin while still catalogued: %v", berr)})
			case deleted && !errors.Is(lerr, fs.ErrNotExist):
				problems = append(problems, Problem{name, fmt.Sprintf("still in the library after the delete: %v", lerr)})
			case deleted && string(bin) != content:
				problems = append(problems, Problem{name, fmt.Sprintf("deleted but not in the recycle bin: %v", berr)})
			}
			if !deleted {
				// Under any name the bin might have given it, too.
				inBin, err := notInBin(w, name, content)
				if err != nil {
					return nil, err
				}
				problems = append(problems, inBin...)
			}
		}
		return problems, nil
	}
}

// episodeLinksAsCommitted checks, before recovery could repair anything,
// that the crash left the episode file delete whole or not at all in the
// catalog: the row and episode 1's link to it, or neither. While the row
// stays, r's videos are still at their library paths: nothing catalogued
// was missing before recovery could put it back.
func episodeLinksAsCommitted(r release) func(context.Context, *World, *store.Store, *Step) ([]Problem, error) {
	return func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
		problems, deleted, err := episodeFileLinks(ctx, st)
		if err != nil || deleted {
			return problems, err
		}
		for name, content := range r.videos {
			if b, err := os.ReadFile(filepath.Join(w.TV, "Severance", "Season 1", name)); err != nil || string(b) != content {
				problems = append(problems, Problem{name, fmt.Sprintf("left its catalogued path before the delete's commit: %v", err)})
			}
		}
		return problems, nil
	}
}

// episodeFileLinks checks the catalog side of the episode file delete:
// the series and both its episodes stay, and either the one file row with
// episode 1 alone linked to it, or no row and no links. deleted is no row.
func episodeFileLinks(ctx context.Context, st *store.Store) (_ []Problem, deleted bool, _ error) {
	var problems []Problem
	var series int
	if err := st.ReaderDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM series`).Scan(&series); err != nil {
		return nil, false, err
	}
	var fileIDs []int64
	frows, err := st.ReaderDB().QueryContext(ctx, `SELECT id FROM episode_files ORDER BY id`)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = frows.Close() }()
	for frows.Next() {
		var id int64
		if err := frows.Scan(&id); err != nil {
			return nil, false, err
		}
		fileIDs = append(fileIDs, id)
	}
	if err := frows.Err(); err != nil {
		return nil, false, err
	}
	// Episode 1 holds the release's file; episode 2 never had one.
	links := map[int64]sql.NullInt64{}
	erows, err := st.ReaderDB().QueryContext(ctx, `SELECT episode_number, episode_file_id FROM episodes WHERE season_number = 1`)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = erows.Close() }()
	for erows.Next() {
		var n int64
		var link sql.NullInt64
		if err := erows.Scan(&n, &link); err != nil {
			return nil, false, err
		}
		links[n] = link
	}
	if err := erows.Err(); err != nil {
		return nil, false, err
	}
	_, has1 := links[1]
	_, has2 := links[2]
	if series != 1 || len(links) != 2 || !has1 || !has2 {
		problems = append(problems, Problem{"episode file delete", fmt.Sprintf("the series or its episodes went: %d series, episodes %v", series, links)})
	}
	deleted = len(fileIDs) == 0
	switch {
	case deleted && (links[1].Valid || links[2].Valid):
		problems = append(problems, Problem{"episode file delete", fmt.Sprintf("no file row but episodes link %v", links)})
	case !deleted && (len(fileIDs) != 1 || !links[1].Valid || links[1].Int64 != fileIDs[0] || links[2].Valid):
		problems = append(problems, Problem{"episode file delete", fmt.Sprintf("file rows %v, episode links %v; want episode 1 alone on the one file", fileIDs, links)})
	}
	return problems, deleted, nil
}

// movedTo4K is the postcondition of the root-folder moves. After every
// recovery the move either happened or did not: the movie, its root folder
// and its files are catalogued below movies-4k, with the folder's untracked
// notes there and the old folder gone, or everything is still below movies
// and nothing is in movies-4k. A completed run must have moved.
func movedTo4K(r release) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		oldRoot, newRoot := w.Movies, filepath.Join(w.Dir, "movies-4k")
		var moviePath, rootFolder string
		if err := st.ReaderDB().QueryRowContext(ctx, `SELECT path, root_folder_path FROM movies WHERE id = 1`).Scan(&moviePath, &rootFolder); err != nil {
			return nil, err
		}
		moved := filepath.Dir(moviePath) == newRoot
		if crashedAt == nil && !moved {
			return []Problem{{"moved movie", "a completed move left the movie below the old root folder"}}, nil
		}
		root, other := oldRoot, newRoot
		if moved {
			root, other = newRoot, oldRoot
		}
		var problems []Problem
		if filepath.Clean(rootFolder) != root || moviePath != filepath.Join(root, "Arrival (2016)") {
			problems = append(problems, Problem{"moved movie", fmt.Sprintf("catalogued at %q in root folder %q, want below %q", moviePath, rootFolder, root)})
		}
		contents, err := catalogContents(ctx, st)
		if err != nil {
			return nil, err
		}
		for name, content := range r.videos {
			if p, ok := contents[ContentSum(content)]; !ok || !strings.HasPrefix(p, root+string(filepath.Separator)) {
				problems = append(problems, Problem{"moved " + name, fmt.Sprintf("not catalogued below %q", root)})
			}
		}
		if b, err := os.ReadFile(filepath.Join(root, "Arrival (2016)", arrivalNotes)); err != nil || string(b) != "notes" {
			problems = append(problems, Problem{"moved " + arrivalNotes, fmt.Sprintf("not in the movie's folder below %q: %v", root, err)})
		}
		if _, err := os.Lstat(filepath.Join(other, "Arrival (2016)")); !errors.Is(err, fs.ErrNotExist) {
			problems = append(problems, Problem{"moved movie", fmt.Sprintf("a movie folder is left below %q", other)})
		}
		return problems, nil
	}
}

// misnameMovieFile imports r and then renames its library file by hand, so
// that RenameFiles has work to do.
func misnameMovieFile(ctx context.Context, w *World, svc *scheduler.Service) error {
	if err := arrival1080.offer(w, "movies", false); err != nil {
		return err
	}
	if err := pollImports(ctx, svc); err != nil {
		return err
	}
	return misname(ctx, w, "movie_files")
}

// misnamedSubtitle is the content of the subtitle misname leaves beside the
// misnamed video.
const misnamedSubtitle = "subtitle of the misnamed video"

var misnamedSubtitleKeeper = invariants.Keeper{Name: "misnamed.en.srt", SHA256: ContentSum(misnamedSubtitle)}

func misname(ctx context.Context, w *World, table string) error {
	var id int64
	var path, rel string
	if err := w.Store.ReaderDB().QueryRowContext(ctx, `SELECT id, path, relative_path FROM `+table+` ORDER BY id LIMIT 1`).Scan(&id, &path, &rel); err != nil {
		return err
	}
	odd := filepath.Join(filepath.Dir(path), "misnamed.mkv")
	if err := os.Rename(path, odd); err != nil {
		return err
	}
	if err := w.WriteFile(filepath.Join(filepath.Dir(path), "misnamed.en.srt"), misnamedSubtitle); err != nil {
		return err
	}
	_, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE `+table+` SET path = ?, relative_path = ? WHERE id = ?`,
		odd, filepath.ToSlash(filepath.Join(filepath.Dir(filepath.FromSlash(rel)), "misnamed.mkv")), id)
	return err
}

// importExtraSubtitles turns on TV sidecar import, with the same hardlink
// setting the scenario gives its importer so planning and transfer agree.
func importExtraSubtitles(ctx context.Context, w *World, hardlink bool) error {
	_, err := w.Store.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key:       "tv_mediamanagement",
		ValueJson: fmt.Sprintf(`{"importExtraFiles":true,"extraFileExtensions":"srt","copyUsingHardlinks":%t}`, hardlink),
		UpdatedAt: w.Now.Format(time.RFC3339),
	})
	return err
}

type verifyFunc = func(context.Context, *World, *store.Store, *Step) ([]Problem, error)

// imported is a postcondition for runs that complete: every video must be
// the content of a catalogued file that is on disk, and every extra must sit
// beside its video, named after the catalogued file. Each file is its own
// subject.
func imported(r release) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		if crashedAt != nil {
			return nil, nil
		}
		catalogued, err := catalogContents(ctx, st)
		if err != nil {
			return nil, err
		}
		var problems []Problem
		for name, content := range r.videos {
			if _, ok := catalogued[ContentSum(content)]; !ok {
				problems = append(problems, Problem{"imported " + name, "not catalogued in the library"})
			}
		}
		for name, content := range r.extras {
			dest := ""
			for video, videoContent := range r.videos {
				stem := strings.TrimSuffix(video, filepath.Ext(video))
				if p, ok := catalogued[ContentSum(videoContent)]; ok && strings.HasPrefix(name, stem) {
					dest = strings.TrimSuffix(p, filepath.Ext(p)) + strings.TrimPrefix(name, stem)
				}
			}
			b, err := os.ReadFile(dest)
			if dest != "" && err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			if dest == "" || string(b) != content {
				problems = append(problems, Problem{"imported " + name, "not beside its imported video"})
			}
		}
		return problems, nil
	}
}

// subtitlesWithVideo is a postcondition for crashed runs, checked after
// recovery: an extra of r whose video is catalogued sits beside it, and one
// whose video is not catalogued is nowhere in the TV library. A video and its
// subtitle commit or roll back together.
func subtitlesWithVideo(r release) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		if crashedAt == nil {
			return nil, nil
		}
		catalogued, err := catalogContents(ctx, st)
		if err != nil {
			return nil, err
		}
		var problems []Problem
		for name, content := range r.extras {
			dest, videoCatalogued := "", false
			for video, videoContent := range r.videos {
				stem := strings.TrimSuffix(video, filepath.Ext(video))
				if p, ok := catalogued[ContentSum(videoContent)]; ok && strings.HasPrefix(name, stem) {
					dest, videoCatalogued = strings.TrimSuffix(p, filepath.Ext(p))+strings.TrimPrefix(name, stem), true
				}
			}
			if videoCatalogued {
				b, err := os.ReadFile(dest)
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					return nil, err
				}
				if string(b) != content {
					problems = append(problems, Problem{"recovered " + name, "its video is catalogued but it is not beside it"})
				}
				continue
			}
			err := filepath.WalkDir(w.TV, func(path string, d fs.DirEntry, err error) error {
				if err != nil || !d.Type().IsRegular() {
					return err
				}
				b, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				if string(b) == content {
					problems = append(problems, Problem{"recovered " + name, fmt.Sprintf("published at %q without its video", path)})
				}
				return nil
			})
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
		}
		return problems, nil
	}
}

// removedFromClient is a postcondition for runs that complete: the client no
// longer lists r and r's files were deleted with it.
func removedFromClient(r release) verifyFunc {
	return func(ctx context.Context, w *World, _ *store.Store, crashedAt *Step) ([]Problem, error) {
		if crashedAt != nil {
			return nil, nil
		}
		items, err := w.Client.GetItems(ctx)
		if err != nil {
			return nil, err
		}
		var problems []Problem
		if slices.ContainsFunc(items, func(it download.DownloadItem) bool { return strings.EqualFold(it.DownloadID, r.id) }) {
			problems = append(problems, Problem{"removed " + r.id, "still listed by the client"})
		}
		if _, err := os.Stat(r.dir(w)); !errors.Is(err, fs.ErrNotExist) {
			problems = append(problems, Problem{"removed " + r.id, "its files were not deleted"})
		}
		return problems, nil
	}
}

// all combines postconditions.
func all(checks ...verifyFunc) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		var out []Problem
		for _, check := range checks {
			problems, err := check(ctx, w, st, crashedAt)
			if err != nil {
				return nil, err
			}
			out = append(out, problems...)
		}
		return out, nil
	}
}

// catalogContents maps the content of each catalogued file on disk to its path.
func catalogContents(ctx context.Context, st *store.Store) (map[string]string, error) {
	rows, err := st.ReaderDB().QueryContext(ctx, `SELECT path FROM movie_files UNION ALL SELECT path FROM episode_files`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if b, err := os.ReadFile(p); err == nil {
			out[ContentSum(string(b))] = p
		}
	}
	return out, rows.Err()
}

// renameRecorded checks that a rename's history matches the catalog: no
// rename recorded while the file keeps its hand-made name, and exactly one,
// naming the new path, once the rename committed. It returns the
// catalogued path, "" when the row is gone.
func renameRecorded(ctx context.Context, st *store.Store, table string) (string, []Problem, error) {
	var path string
	err := st.ReaderDB().QueryRowContext(ctx, `SELECT path FROM `+table+` ORDER BY id LIMIT 1`).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", []Problem{{"renamed " + table, "the catalog row is gone"}}, nil
	}
	if err != nil {
		return "", nil, err
	}
	history, err := renameHistory(ctx, st)
	if err != nil {
		return "", nil, err
	}
	switch moved := filepath.Base(path) != "misnamed.mkv"; {
	case !moved && len(history) != 0:
		return path, []Problem{{"renamed " + table, fmt.Sprintf("the rename did not commit but history records %v", history)}}, nil
	case moved && (len(history) != 1 || history[0] != path):
		return path, []Problem{{"renamed " + table, fmt.Sprintf("the rename to %q committed but history records %v", path, history)}}, nil
	}
	return path, nil, nil
}

// renameRecordedAtTheCrash is renameRecorded as the crashed process left
// the store, before recovery could fill in what the rename's commit left
// out.
func renameRecordedAtTheCrash(table string) func(context.Context, *World, *store.Store, *Step) ([]Problem, error) {
	return func(ctx context.Context, _ *World, st *store.Store, _ *Step) ([]Problem, error) {
		_, problems, err := renameRecorded(ctx, st, table)
		return problems, err
	}
}

// renamed is the postcondition of the rename scenarios: after recovery
// from any crash, and after a completed run, the file is still catalogued
// in table under the name the crash left on its side of the commit, holds
// r's content and has its subtitle beside it under the same stem, and the
// rename is in the history exactly when it committed, naming that path;
// after a completed run it is no longer under the hand-made name.
func renamed(r release, table string) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		problems, err := catalogKeptItsOutcome(ctx, w, st)
		if err != nil {
			return nil, err
		}
		path, recorded, err := renameRecorded(ctx, st, table)
		if err != nil {
			return nil, err
		}
		problems = append(problems, recorded...)
		if path == "" {
			return problems, nil
		}
		if crashedAt == nil && filepath.Base(path) == "misnamed.mkv" {
			problems = append(problems, Problem{"renamed " + table, "the file kept its hand-made name"})
		}
		b, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if !slices.Contains(slices.Collect(maps.Values(r.videos)), string(b)) {
			problems = append(problems, Problem{"renamed " + table, "the catalogued file does not hold the imported content"})
		}
		sub, err := os.ReadFile(strings.TrimSuffix(path, filepath.Ext(path)) + ".en.srt")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if string(sub) != misnamedSubtitle {
			problems = append(problems, Problem{"renamed " + table, "the subtitle is not beside the renamed file"})
		}
		return problems, nil
	}
}

// renameHistory lists the destination of every rename history row.
func renameHistory(ctx context.Context, st *store.Store) ([]string, error) {
	rows, err := st.ReaderDB().QueryContext(ctx, `SELECT data_json FROM history WHERE event_type = 'renamed' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var data struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			return nil, err
		}
		out = append(out, data.Path)
	}
	return out, rows.Err()
}

// transferred is a postcondition for first imports that leave the download
// seeding: each catalogued video is the download's file itself when
// hardlinking, and a separate copy otherwise.
func transferred(r release, hardlink bool) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		if crashedAt != nil {
			return nil, nil
		}
		catalogued, err := catalogContents(ctx, st)
		if err != nil {
			return nil, err
		}
		var problems []Problem
		for name, content := range r.videos {
			dest, ok := catalogued[ContentSum(content)]
			if !ok {
				continue
			}
			src, err := os.Stat(filepath.Join(r.dir(w), name))
			if err != nil {
				return nil, err
			}
			dst, err := os.Stat(dest)
			if err != nil {
				return nil, err
			}
			if os.SameFile(src, dst) != hardlink {
				problems = append(problems, Problem{"transferred " + name, fmt.Sprintf("same file as the download = %v, want %v", !hardlink, hardlink)})
			}
		}
		return problems, nil
	}
}

// recycled is a postcondition for upgrades with a recycle bin: after a
// completed run the replaced file's content is at rel under the bin.
// recycled checks that the replaced file at rel below the library reached
// the recycle bin. With library set it checks every replay too: while the
// reopened catalog still holds the replaced file, as before the upgrade
// committed, it is at rel with its bytes; once it does not, it is in the bin.
func recycled(rel, content string, library func(*World) string) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		if crashedAt != nil {
			if library == nil {
				return nil, nil
			}
			catalogued, err := catalogContents(ctx, st)
			if err != nil {
				return nil, err
			}
			if at, ok := catalogued[ContentSum(content)]; ok {
				if at != filepath.Join(library(w), rel) {
					return []Problem{{"recycled " + rel, fmt.Sprintf("the replaced file is catalogued at %q", at)}}, nil
				}
				return nil, nil
			}
		}
		b, err := os.ReadFile(filepath.Join(w.RecycleBin, rel))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if string(b) != content {
			return []Problem{{"recycled " + rel, "the replaced file is not in the recycle bin"}}, nil
		}
		return nil, nil
	}
}

func withSubtitle(r release) release {
	r.extras = map[string]string{}
	for name := range r.videos {
		r.extras[strings.TrimSuffix(name, ".mkv")+".en.srt"] = "subtitle of " + name
	}
	return r
}

func concat(groups ...[]invariants.Keeper) []invariants.Keeper {
	var out []invariants.Keeper
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

func scenarios() []Scenario {
	severanceSub := withSubtitle(severance1080)
	// The old release's subtitle has the new one's library name, so the
	// upgrade replaces an occupied subtitle destination.
	severanceOldSub := withSubtitle(severance720)
	return append([]Scenario{
		{
			Name: "movie/first-import-hardlink", RequiredSteps: []string{"link "}, Short: true,
			Seed: offerMovie(arrival1080, false), Configure: hardlinks(true), Run: runPoll,
			Verify:  all(imported(arrival1080), transferred(arrival1080, true)),
			Keepers: arrival1080.keepers(),
		},
		{
			Name: "movie/first-import-copy",
			Seed: offerMovie(arrival1080, false), Configure: hardlinks(false), Run: runPoll,
			Verify:  all(imported(arrival1080), transferred(arrival1080, false)),
			Keepers: arrival1080.keepers(),
		},
		{
			Name: "movie/first-import-move", RemovesDownload: true, Short: true,
			Seed: offerMovie(arrival1080, true), Configure: hardlinks(false), Run: runPoll,
			Verify:  all(imported(arrival1080), removedFromClient(arrival1080)),
			Keepers: arrival1080.keepers(),
		},
		{
			Name: "movie/first-import-cross-device-move", RemovesDownload: true, Short: true,
			// The move removes its held source itself: a copy that left it
			// for the client's removal is no move.
			RequiredSteps: []string{
				"create movies/Arrival (2016)/" + arrival1080.title + ".mkv.",
				"remove downloads/" + arrival1080.title + "/.telecine-source-*/" + arrival1080.title + ".mkv$",
			},
			Seed: offerMovie(arrival1080, true), Configure: crossDevice, Run: runPoll,
			Verify:  all(imported(arrival1080), removedFromClient(arrival1080)),
			Keepers: arrival1080.keepers(),
		},
		{
			Name:      "movie/upgrade",
			Seed:      func(ctx context.Context, w *World) error { _, err := addArrival(ctx, w); return err },
			Configure: hardlinks(true), Setup: importFirst(arrival720, arrival1080, "movies"), Run: runPoll,
			Verify:  imported(arrival1080),
			Keepers: concat(arrival1080.keepers(), arrival1080.supersedes(arrival720)),
		},
		{
			Name: "movie/upgrade-to-recycle-bin", Short: true,
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addArrival(ctx, w); err != nil {
					return err
				}
				return storeRecycleBin(ctx, w)
			},
			Configure: func(w *World, cfg *importer.Config) { cfg.HardlinkEnabled = true; recycleBin(w, cfg) },
			Setup:     importFirst(arrival720, arrival1080, "movies"), Run: runPoll,
			Verify:  all(imported(arrival1080), recycled("Arrival (2016)/Arrival.2016.720p.WEB-DL.x264-OLD.mkv", arrival720.videos["Arrival.2016.720p.WEB-DL.x264-OLD.mkv"], func(w *World) string { return w.Movies })),
			Keepers: concat(arrival1080.keepers(), arrival720.keepers()),
		},
		{
			Name: "movie/download-id-reuse",
			Seed: func(ctx context.Context, w *World) error {
				if err := w.UseUsenetClient(ctx); err != nil {
					return err
				}
				_, err := addArrival(ctx, w)
				return err
			},
			// The reused job completes after the first import with new content.
			// No committed placement took that content, so it is imported: the
			// new release is placed, the old file is retired in favour of it, and
			// only then is the job removed from the client. The new content must
			// survive every abort point, so a removal before the commit fails.
			RemovesDownload: true,
			RequiredSteps: []string{
				"link downloads/" + arrivalReused.title,
				// The old file is held for retirement only after the commit.
				"x264-GRP.mkv -> movies/Arrival (2016)/.telecine-source-",
				"client-remove " + arrivalReused.id,
			},
			Configure: hardlinks(true), Setup: importFirst(arrival1080, arrivalReused, "movies"), Run: runPoll,
			Verify:  all(imported(arrivalReused), removedFromClient(arrivalReused), retiredOnceReplaced(arrival1080, arrivalReused)),
			Keepers: concat(arrivalReused.keepers(), arrivalReused.supersedes(arrival1080)),
		},
		{
			// Serving resumes after every abort point and the poll runs again.
			// The download must end imported and removed, and every removal,
			// before or after the restart, must have its proof: the job's
			// import commits with its catalog row, so no crash leaves an import
			// whose removal rests on anything else.
			Name: "movie/client-removal-resume", RemovesDownload: true, Resume: true,
			RequiredSteps: []string{"client-remove " + arrival1080.id},
			Seed:          offerMovie(arrival1080, true), Configure: hardlinks(true), Run: runPoll,
			BeforeRecovery: importedWithItsJob(arrival1080),
			Verify:         all(imported(arrival1080), removedFromClient(arrival1080)),
			Keepers:        arrival1080.keepers(),
		},
		{
			// A client that names no generation for its item (a blackhole, or
			// one without timestamps): the download is imported and kept in
			// the client, whatever the poll does after a restart (I6).
			Name: "movie/unknown-generation-kept", Resume: true,
			Seed: func(ctx context.Context, w *World) error {
				w.Client.HideGeneration(true)
				return offerMovie(arrival1080, true)(ctx, w)
			},
			Configure: hardlinks(true), Run: runPoll,
			Verify:  all(imported(arrival1080), keptInClient(arrival1080)),
			Keepers: arrival1080.keepers(),
		},
		{
			// The client reuses the job id for new content after Telecine
			// authorised removing the first and before it removed it. After the
			// restart only the new content's own proof may remove it.
			Name: "movie/download-id-reuse-after-authorise", RemovesDownload: true, Resume: true,
			Seed: func(ctx context.Context, w *World) error {
				if err := w.UseUsenetClient(ctx); err != nil {
					return err
				}
				if err := arrivalReused.write(w); err != nil {
					return err
				}
				return offerMovie(arrival1080, true)(ctx, w)
			},
			Configure: hardlinks(true), Run: runPoll,
			WhileDown: swapWhenAuthorised(arrival1080, arrivalReused, "movies"),
			Verify:    reusedOnlyIfSwapped(arrival1080, arrivalReused),
			Keepers:   concat(arrivalReused.keepers(), arrivalReused.supersedes(arrival1080)),
		},
		{
			// A torrent imported earlier is added again and fails. Its files
			// may be all that is left of what the import read, so the failed
			// download is not removed, even with failed-download removal on.
			Name: "movie/failed-after-import-kept",
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addArrival(ctx, w); err != nil {
					return err
				}
				_, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_failed_downloads = 1 WHERE id = ?`, w.Client.cfg.ID)
				return err
			},
			Configure: hardlinks(true),
			Setup: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				if err := arrival1080.offer(w, "movies", false); err != nil {
					return err
				}
				if err := pollImports(ctx, svc); err != nil {
					return err
				}
				w.Now = w.Now.Add(generationGap)
				item := w.CompletedItem(arrival1080.id, arrival1080.title, arrival1080.dir(w), w.Now.Add(-time.Minute), "movies", true)
				item.Status = download.ItemStatusFailed
				w.Client.SetItems(item)
				return nil
			},
			Run: func(ctx context.Context, _ *World, svc *scheduler.Service) error {
				_, err := svc.RefreshMonitoredDownloads(ctx)
				return err
			},
			Verify:  keptInClient(arrival1080),
			Keepers: arrival1080.keepers(),
		},
		{
			// The user removes a download from the queue and its client.
			// Their request is the removal's authority.
			Name: "movie/queue-remove-from-client", RemovesDownload: true,
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addArrival(ctx, w); err != nil {
					return err
				}
				return offerDownloading(w, arrival1080, "movies")
			},
			Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
			Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				return svc.RemoveTrackedDownload(ctx, scheduler.QueueItemID(w.Client.cfg.ID, arrival1080.id), true, false, true)
			},
			Verify: removedFromClient(arrival1080),
		},
		{
			// After a restart, the queue is what it was before it, without the
			// live progress only the client can report.
			// The last step is the harness's commit after the poll, named for
			// its goroutine: a crash there restarts with the job committed.
			Name: "movie/restart-mid-download", RequiredSteps: []string{"commit crashtest.pollAndSnapshotQueue$"},
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addArrival(ctx, w); err != nil {
					return err
				}
				return offerDownloading(w, arrival1080, "movies")
			},
			Run: pollAndSnapshotQueue, BeforeRecovery: recordCommittedJobs,
			Verify: sameQueueAfterRestart,
		},
		{
			// The client reuses the job id for new content while Telecine is
			// down. After the restart the new content is imported, and a
			// removal is only ever of the generation that was proven.
			Name: "movie/download-id-reuse-while-down", RemovesDownload: true, Resume: true,
			RequiredSteps: []string{"client-remove " + arrival1080.id},
			Seed: func(ctx context.Context, w *World) error {
				if err := w.UseUsenetClient(ctx); err != nil {
					return err
				}
				return offerMovie(arrival1080, true)(ctx, w)
			},
			Configure: hardlinks(true), Run: runPoll,
			WhileDown: func(_ context.Context, w *World) error {
				w.Now = w.Now.Add(generationGap)
				return arrivalReused.offer(w, "movies", true)
			},
			Verify:  all(imported(arrivalReused), removedFromClient(arrivalReused)),
			Keepers: concat(arrivalReused.keepers(), arrivalReused.supersedes(arrival1080)),
		},
		{
			Name: "movie/rename", RequiredSteps: []string{"misnamed.en.srt -> "},
			Seed:      func(ctx context.Context, w *World) error { _, err := addArrival(ctx, w); return err },
			Configure: hardlinks(true), Setup: misnameMovieFile,
			Run: func(ctx context.Context, _ *World, svc *scheduler.Service) error {
				_, err := svc.RenameMovies(ctx, []int64{1})
				return err
			},
			BeforeRecovery: renameRecordedAtTheCrash("movie_files"),
			Verify:         renamed(arrival1080, "movie_files"),
			Keepers:        append(arrival1080.keepers(), misnamedSubtitleKeeper),
		},
		{Name: "movie/import-with-sidecars", Skip: "movie imports have no extra-file handling; only TV imports sidecars"},
		{
			Name: "movie/root-folder-move", RequiredSteps: []string{"rename movies/Arrival (2016) -> movies-4k/Arrival (2016)"},
			Seed: seedSecondMovieRoot, Configure: hardlinks(true), Setup: importArrival, Run: moveArrivalTo4K,
			Verify: movedTo4K(arrival1080), Keepers: arrival1080.keepers(),
		},
		{
			Name: "movie/root-folder-move-cross-device", RequiredSteps: []string{"mkdir movies-4k/Arrival (2016).", "rename movies-4k/Arrival (2016).", "remove movies/Arrival (2016)$"},
			Seed: seedSecondMovieRoot, Setup: importArrival, Run: moveArrivalTo4K,
			Configure: func(w *World, cfg *importer.Config) {
				cfg.HardlinkEnabled = true
				cfg.FS = hookfs.CrossDevice(filepath.Join(w.Dir, "movies-4k"), nil)
			},
			Verify: movedTo4K(arrival1080), Keepers: arrival1080.keepers(),
		},
		{
			Name: "movie/delete-file", RequiredSteps: []string{"remove movies/Arrival (2016)/.telecine-source-*/" + arrival1080.title + ".mkv$"},
			Seed:      func(ctx context.Context, w *World) error { _, err := addArrival(ctx, w); return err },
			Configure: hardlinks(true), Setup: importArrival, Run: deleteArrivalFile,
			Verify: deletedFile(arrival1080, false),
		},
		{
			// The bin already exists on the library's filesystem.
			Name: "movie/delete-file-to-recycle-bin", RequiredSteps: []string{" -> recycle/Arrival (2016)/"},
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addArrival(ctx, w); err != nil {
					return err
				}
				if info, err := os.Stat(w.RecycleBin); err != nil || !info.IsDir() {
					return fmt.Errorf("the recycle bin %q should already exist: %v", w.RecycleBin, err)
				}
				return storeRecycleBin(ctx, w)
			},
			Configure: hardlinks(true), Setup: importArrival, Run: deleteArrivalFile,
			Verify:  deletedFile(arrival1080, true),
			Keepers: arrival1080.keepers(),
		},
		{
			// The bin does not exist yet: the delete creates it.
			Name: "movie/delete-file-to-first-use-recycle-bin", RequiredSteps: []string{"mkdir recycle$", " -> recycle/Arrival (2016)/"},
			Seed:      seedFirstUseRecycleBin,
			Configure: hardlinks(true), Setup: importArrival, Run: deleteArrivalFile,
			Verify:  deletedFile(arrival1080, true),
			Keepers: arrival1080.keepers(),
		},
		{
			// The bin is on another filesystem: the held video is copied
			// there, verified and published, and only then is the hold removed.
			Name: "movie/delete-file-to-recycle-bin-cross-device", RequiredSteps: []string{"create recycle/Arrival (2016)/" + arrival1080.title + ".mkv."},
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addArrival(ctx, w); err != nil {
					return err
				}
				return storeRecycleBin(ctx, w)
			},
			Configure: func(w *World, cfg *importer.Config) {
				cfg.HardlinkEnabled = true
				cfg.FS = hookfs.CrossDevice(w.RecycleBin, nil)
			},
			Setup: importArrival, Run: deleteArrivalFile,
			Verify:  deletedFile(arrival1080, true),
			Keepers: arrival1080.keepers(),
		},
		{
			Name: "movie/delete-with-recycle-bin", RequiredSteps: []string{"recycle/Arrival (2016)/", "remove movies/Arrival (2016)$"},
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addArrival(ctx, w); err != nil {
					return err
				}
				return storeRecycleBin(ctx, w)
			},
			Configure: hardlinks(true), Setup: importArrival, Run: deleteArrival,
			BeforeRecovery: folderInPlaceWhileCatalogued("movies", func(w *World) string { return w.Movies }, "Arrival (2016)", arrivalFolderFiles(), slices.Collect(maps.Keys(arrival1080.videos))...),
			Verify:         deletedFolder("movies", func(w *World) string { return w.Movies }, "Arrival (2016)", arrivalFolderFiles(), slices.Collect(maps.Keys(arrival1080.videos))...),
			Keepers:        arrival1080.keepers(),
		},

		{
			Name: "tv/first-import-hardlink", RequiredSteps: []string{"link "}, Short: true,
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				return severance1080.offer(w, "tv", false)
			},
			Configure: hardlinks(true), Run: runPoll, Verify: all(imported(severance1080), transferred(severance1080, true)),
			Keepers: severance1080.keepers(),
		},
		{
			// Serving resumes after every abort point and the poll runs again.
			// The download must end imported and removed, and every removal,
			// before or after the restart, must have its proof.
			Name: "tv/client-removal-resume", RemovesDownload: true, Resume: true,
			RequiredSteps: []string{"client-remove " + severance1080.id},
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				return severance1080.offer(w, "tv", true)
			},
			Configure: hardlinks(true), Run: runPoll, Verify: all(imported(severance1080), removedFromClient(severance1080)),
			Keepers: severance1080.keepers(),
		},
		{
			Name: "tv/first-import-copy",
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				return severance1080.offer(w, "tv", false)
			},
			Configure: hardlinks(false), Run: runPoll, Verify: all(imported(severance1080), transferred(severance1080, false)), Keepers: severance1080.keepers(),
		},
		{
			Name: "tv/upgrade-with-sidecars",
			Seed: func(ctx context.Context, w *World) error {
				if err := importExtraSubtitles(ctx, w, true); err != nil {
					return err
				}
				_, err := addSeries(ctx, w, "Severance", 371980, 2, severanceOldSub, severanceSub)
				return err
			},
			// An old subtitle already sits where the new one goes, so promoting
			// it takes the exclusive-rename path.
			Configure: hardlinks(true), Run: runPoll,
			Setup: importFirstThen(severanceOldSub, severanceSub, "tv", func(_ context.Context, w *World) error {
				return w.WriteFile(filepath.Join(w.TV, displacedSubtitle), displacedSubtitleContent)
			}),
			RequiredSteps: []string{"(no replace)"},
			// Recovery keeps the catalog as the crash left it: a lost row of
			// the old episode cannot pass as an upgrade nothing rolled back.
			Verify: all(oneReleaseCatalogued(severanceOldSub, severanceSub), imported(severanceSub), subtitlesWithVideo(severanceSub), displacedSubtitleRestored(severanceOldSub),
				func(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
					return catalogKeptItsOutcome(ctx, w, st)
				}),
			Keepers: concat(severanceSub.keepers(), severanceSub.supersedes(severanceOldSub)),
		},
		{
			Name: "tv/first-import-cross-device-move", RemovesDownload: true,
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				return severance1080.offer(w, "tv", true)
			},
			Configure: crossDevice, Run: runPoll, Verify: all(imported(severance1080), removedFromClient(severance1080)),
			Keepers: severance1080.keepers(),
		},
		{
			Name: "tv/season-pack", RemovesDownload: true, Short: true,
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Andor", 389676, 3, andorPack); err != nil {
					return err
				}
				return andorPack.offer(w, "tv", true)
			},
			Configure: hardlinks(false), Run: runPoll, Verify: all(imported(andorPack), removedFromClient(andorPack)),
			Keepers: andorPack.keepers(),
		},
		{
			Name: "tv/upgrade",
			Seed: func(ctx context.Context, w *World) error {
				_, err := addSeries(ctx, w, "Severance", 371980, 2, severance720, severance1080)
				return err
			},
			Configure: hardlinks(true), Setup: importFirst(severance720, severance1080, "tv"), Run: runPoll,
			Verify:  imported(severance1080),
			Keepers: concat(severance1080.keepers(), severance1080.supersedes(severance720)),
		},
		{
			Name: "tv/upgrade-to-recycle-bin",
			Seed: func(ctx context.Context, w *World) error {
				_, err := addSeries(ctx, w, "Severance", 371980, 2, severance720, severance1080)
				return err
			},
			Configure: func(w *World, cfg *importer.Config) { cfg.HardlinkEnabled = true; recycleBin(w, cfg) },
			Setup:     importFirst(severance720, severance1080, "tv"), Run: runPoll,
			Verify:  all(imported(severance1080), recycled("Severance/Season 1/Severance.S01E01.720p.WEB-DL.x264-OLD.mkv", severance720.videos["Severance.S01E01.720p.WEB-DL.x264-OLD.mkv"], nil)),
			Keepers: concat(severance1080.keepers(), severance720.keepers()),
		},
		{
			Name: "tv/import-with-sidecars", RemovesDownload: true, Short: true,
			Seed: func(ctx context.Context, w *World) error {
				if err := importExtraSubtitles(ctx, w, false); err != nil {
					return err
				}
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severanceSub); err != nil {
					return err
				}
				return severanceSub.offer(w, "tv", true)
			},
			Configure: hardlinks(false), Run: runPoll,
			Verify:  all(imported(severanceSub), subtitlesWithVideo(severanceSub), removedFromClient(severanceSub)),
			Keepers: concat(severanceSub.keepers(), []invariants.Keeper{{Name: "subtitle", SHA256: ContentSum(severanceSub.extras["Severance.S01E01.1080p.WEB-DL.x264-GRP.en.srt"])}}),
		},
		{
			// The subtitle is copied across file systems and its source is
			// removed only after the commit, like its video's.
			Name: "tv/import-with-sidecars-cross-device", RemovesDownload: true,
			Seed: func(ctx context.Context, w *World) error {
				if err := importExtraSubtitles(ctx, w, false); err != nil {
					return err
				}
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severanceSub); err != nil {
					return err
				}
				return severanceSub.offer(w, "tv", true)
			},
			RequiredSteps: []string{
				"create tv/Severance/Season 1/Severance.S01E01.1080p.WEB-DL.x264-GRP.en.srt",
				"rename downloads/" + severanceSub.title + "/Severance.S01E01.1080p.WEB-DL.x264-GRP.en.srt -> downloads/" + severanceSub.title + "/.telecine-source-*/Severance.S01E01.1080p.WEB-DL.x264-GRP.en.srt",
			},
			Configure: crossDevice, Run: runPoll,
			Verify:  all(imported(severanceSub), subtitlesWithVideo(severanceSub), removedFromClient(severanceSub)),
			Keepers: concat(severanceSub.keepers(), []invariants.Keeper{{Name: "subtitle", SHA256: ContentSum(severanceSub.extras["Severance.S01E01.1080p.WEB-DL.x264-GRP.en.srt"])}}),
		},
		{
			Name: "tv/download-id-reuse",
			Seed: func(ctx context.Context, w *World) error {
				if err := w.UseUsenetClient(ctx); err != nil {
					return err
				}
				_, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080)
				return err
			},
			// The replacement is grabbed after the first import, then completes.
			Configure: hardlinks(true), Run: runPoll,
			Setup: importFirstThen(severance1080, severanceReused, "tv", func(ctx context.Context, w *World) error {
				return recordGrab(ctx, w, w.Now.Add(severanceReused.addedAt-15*time.Minute), 1, severanceReused)
			}),
			Verify:  imported(severanceReused),
			Keepers: concat(severanceReused.keepers(), severanceReused.supersedes(severance1080)),
		},
		{
			// The client reuses a TV job's id for new content while Telecine
			// is down. After the restart the new content is imported as a job
			// of its own; a removal is only ever of a generation proven.
			Name: "tv/download-id-reuse-while-down", RemovesDownload: true, Resume: true,
			RequiredSteps: []string{"client-remove " + severance1080.id},
			Seed: func(ctx context.Context, w *World) error {
				if err := w.UseUsenetClient(ctx); err != nil {
					return err
				}
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				return severance1080.offer(w, "tv", true)
			},
			Configure: hardlinks(true), Run: runPoll,
			WhileDown: func(_ context.Context, w *World) error {
				w.Now = w.Now.Add(generationGap)
				return severanceReused.offer(w, "tv", true)
			},
			Verify:  imported(severanceReused),
			Keepers: concat(severanceReused.keepers(), severanceReused.supersedes(severance1080)),
		},
		{
			// As movie/download-id-reuse-after-authorise, for an episode: the
			// client replaces the item Telecine authorised removing.
			Name: "tv/download-id-reuse-after-authorise", RemovesDownload: true, Resume: true,
			Seed: func(ctx context.Context, w *World) error {
				if err := w.UseUsenetClient(ctx); err != nil {
					return err
				}
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				if err := severanceReused.write(w); err != nil {
					return err
				}
				return severance1080.offer(w, "tv", true)
			},
			Configure: hardlinks(true), Run: runPoll,
			WhileDown: swapWhenAuthorised(severance1080, severanceReused, "tv"),
			Verify:    importedOrSwapped(severance1080, severanceReused),
			Keepers:   concat(severanceReused.keepers(), severanceReused.supersedes(severance1080)),
		},
		{
			// A client that names no generation: the episode is imported and
			// the download kept, whatever the poll does after a restart (I6).
			Name: "tv/unknown-generation-kept", Resume: true,
			Seed: func(ctx context.Context, w *World) error {
				w.Client.HideGeneration(true)
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				return severance1080.offer(w, "tv", true)
			},
			Configure: hardlinks(true), Run: runPoll,
			Verify:  all(imported(severance1080), keptInClient(severance1080)),
			Keepers: severance1080.keepers(),
		},
		{
			// A season pack whose third video matches no episode Telecine
			// knows: the two it can take are imported, one group each, and the
			// download with the third stays in the client at every abort point.
			Name: "tv/season-pack-partial-kept", Resume: true,
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Andor", 389676, 2, andorPack); err != nil {
					return err
				}
				return andorPack.offer(w, "tv", true)
			},
			Configure: hardlinks(true), Run: func(ctx context.Context, _ *World, svc *scheduler.Service) error {
				_, err := svc.RefreshMonitoredDownloads(ctx)
				return err
			},
			Verify:  all(importedEpisodes(andorPack, "S01E01", "S01E02"), keptInClient(andorPack)),
			Keepers: andorPack.keepers(),
		},
		{
			// A grab of E01 whose download also holds a matched E02: E01's
			// commit does not complete the job, and the download is removed
			// only once E02 is imported too. At every abort point between,
			// E02 is in the library or still in the download.
			Name: "tv/extra-episode-kept", Resume: true,
			Seed: func(ctx context.Context, w *World) error {
				series, err := addSeries(ctx, w, "Severance", 371980, 2)
				if err != nil {
					return err
				}
				eps, err := w.Store.ReadQueries().ListEpisodesBySeries(ctx, series.ID)
				if err != nil {
					return err
				}
				var e01 int64
				for _, ep := range eps {
					if ep.EpisodeNumber == 1 {
						e01 = ep.ID
					}
				}
				if err := w.RecordTVGrab(ctx, w.Now.Add(-2*time.Hour), series.ID, severanceExtra.id, severanceExtra.title, e01); err != nil {
					return err
				}
				return severanceExtra.offer(w, "tv", true)
			},
			Configure: hardlinks(true), Run: func(ctx context.Context, _ *World, svc *scheduler.Service) error {
				_, err := svc.RefreshMonitoredDownloads(ctx)
				return err
			},
			Verify:  importedEpisodes(severanceExtra, "S01E01", "S01E02"),
			Keepers: severanceExtra.keepers(),
		},
		{
			// A torrent imported earlier is added again and fails. Its files
			// may be all that is left of what the import read, so the failed
			// download is not removed, even with failed-download removal on.
			Name: "tv/failed-after-import-kept",
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				_, err := w.Store.WriterDB().ExecContext(ctx, `UPDATE download_clients SET remove_failed_downloads = 1 WHERE id = ?`, w.Client.cfg.ID)
				return err
			},
			Configure: hardlinks(true),
			Setup: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				if err := severance1080.offer(w, "tv", false); err != nil {
					return err
				}
				if err := pollImports(ctx, svc); err != nil {
					return err
				}
				w.Now = w.Now.Add(generationGap)
				item := w.CompletedItem(severance1080.id, severance1080.title, severance1080.dir(w), w.Now.Add(-time.Minute), "tv", true)
				item.Status = download.ItemStatusFailed
				w.Client.SetItems(item)
				return nil
			},
			Run: func(ctx context.Context, _ *World, svc *scheduler.Service) error {
				_, err := svc.RefreshMonitoredDownloads(ctx)
				return err
			},
			Verify:  keptInClient(severance1080),
			Keepers: severance1080.keepers(),
		},
		{
			// The user removes a TV download from the queue and its client.
			// Their request is the removal's authority.
			Name: "tv/queue-remove-from-client", RemovesDownload: true,
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				return offerDownloading(w, severance1080, "tv")
			},
			Setup: func(ctx context.Context, _ *World, svc *scheduler.Service) error { return poll(ctx, svc) },
			Run: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				return svc.RemoveTVQueueItem(ctx, scheduler.QueueItemID(w.Client.cfg.ID, severance1080.id), true, false, true)
			},
			Verify: removedFromClient(severance1080),
		},
		{
			// After a restart, the TV queue is what it was before it, without
			// the live progress only the client can report.
			// The last step is the harness's commit after the poll, named for
			// its goroutine: a crash there restarts with the job committed.
			Name: "tv/restart-mid-download", RequiredSteps: []string{"commit crashtest.pollAndSnapshotQueue$"},
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				return offerDownloading(w, severance1080, "tv")
			},
			Run: pollAndSnapshotQueue, BeforeRecovery: recordCommittedJobs,
			Verify: sameQueueAfterRestart,
		},
		{
			// A season pack keeps every episode it was grabbed for across a
			// restart, not just the one its Sonarr record names. Season 1
			// has a fourth episode the pack was not grabbed for, so the
			// grabbed episodes are not what the pack's title would name.
			Name: "tv/restart-mid-pack-download", RequiredSteps: []string{"commit crashtest.pollAndSnapshotQueue$"},
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Andor", 389676, 4, andorPack); err != nil {
					return err
				}
				return offerDownloading(w, andorPack, "tv")
			},
			Run: pollAndSnapshotQueue, BeforeRecovery: recordCommittedJobs,
			Verify: all(sameQueueAfterRestart, baselineTracksEpisodes(1, 2, 3)),
		},
		{
			Name: "tv/rename", RequiredSteps: []string{"misnamed.en.srt -> "},
			Seed: func(ctx context.Context, w *World) error {
				_, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080)
				return err
			},
			Configure: hardlinks(true),
			Setup: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				if err := severance1080.offer(w, "tv", false); err != nil {
					return err
				}
				if err := pollImports(ctx, svc); err != nil {
					return err
				}
				return misname(ctx, w, "episode_files")
			},
			Run: func(ctx context.Context, _ *World, svc *scheduler.Service) error {
				_, err := svc.RenameSeries(ctx, []int64{1}, nil)
				return err
			},
			BeforeRecovery: renameRecordedAtTheCrash("episode_files"),
			Verify:         renamed(severance1080, "episode_files"),
			Keepers:        append(severance1080.keepers(), misnamedSubtitleKeeper),
		},
		{Name: "tv/root-folder-move", Skip: "the Sonarr API only changes a series' stored path; it never moves files on disk"},
		{
			Name: "tv/delete-with-recycle-bin", RequiredSteps: []string{"recycle/Severance/", "remove tv/Severance$"},
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				return storeRecycleBin(ctx, w)
			},
			Configure: hardlinks(true),
			Setup: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				if err := severance1080.offer(w, "tv", false); err != nil {
					return err
				}
				if err := pollImports(ctx, svc); err != nil {
					return err
				}
				return w.WriteFile(filepath.Join(w.TV, "Severance", severanceNotes), "notes")
			},
			Run:            deleteSeverance,
			BeforeRecovery: folderInPlaceWhileCatalogued("series", func(w *World) string { return w.TV }, "Severance", severanceFolderFiles(), severanceVideos()...),
			Verify:         deletedFolder("series", func(w *World) string { return w.TV }, "Severance", severanceFolderFiles(), severanceVideos()...),
			Keepers:        severance1080.keepers(),
		},
		{
			// An episode file deleted into the bin: the series and episode
			// stay, and the file's row, the episode's link and the video
			// change together.
			Name: "tv/delete-episode-file-to-recycle-bin", RequiredSteps: []string{" -> recycle/Severance/Season 1/"},
			Seed: func(ctx context.Context, w *World) error {
				if _, err := addSeries(ctx, w, "Severance", 371980, 2, severance1080); err != nil {
					return err
				}
				return storeRecycleBin(ctx, w)
			},
			Configure: hardlinks(true),
			Setup: func(ctx context.Context, w *World, svc *scheduler.Service) error {
				if err := severance1080.offer(w, "tv", false); err != nil {
					return err
				}
				return pollImports(ctx, svc)
			},
			Run: func(ctx context.Context, w *World, _ *scheduler.Service) error {
				var id int64
				if err := w.Store.ReaderDB().QueryRowContext(ctx, `SELECT id FROM episode_files`).Scan(&id); err != nil {
					return err
				}
				lib := library.NewSeriesService(w.Store, nil, library.WithSeriesClock(w.clock), library.WithSeriesFS(w.FS))
				return lib.DeleteEpisodeFile(ctx, id, true)
			},
			BeforeRecovery: episodeLinksAsCommitted(severance1080),
			Verify:         deletedEpisodeFile(severance1080),
			Keepers:        severance1080.keepers(),
		},
	}, append(subtitleScenarios(), migrationScenarios()...)...)
}
