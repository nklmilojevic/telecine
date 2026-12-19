package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// An episode download job's import is recorded on the job: the plan it froze
// is its plan_json, and what it imported are the placements its committed
// file journal groups made (file_ops rows with its job_id). The job is
// imported in the commit of the group after which every episode the plan
// targets has an imported video.

// episodeImportPlan is an episode download job's import as first planned.
// The importer records observations, not permission to remove client data.
type episodeImportPlan struct {
	SourceRoot  string                  `json:"sourceRoot"`
	Targets     episodeTargets          `json:"targets,omitempty"`
	ClientTitle string                  `json:"clientTitle,omitempty"`
	Inventory   map[string]fileIdentity `json:"inventory,omitempty"` // Every video under SourceRoot, with its content, when first planned.
	EpisodeIDs  []int64                 `json:"episodeIds"`
	Videos      map[string][]int64      `json:"videos"`
	Sidecars    []string                `json:"sidecars"`
	Unmatched   []string                `json:"unmatched"`
	// Unplaced are sidecars matched to an episode that the import could not
	// install; the download is not fully imported while one is in it.
	Unplaced []string `json:"unplaced,omitempty"`
	// Present are videos whose destination already held them, by the
	// episode file there: imported without a placement, so they count for
	// the import but prove nothing about removing the download.
	Present map[string]int64 `json:"present,omitempty"`
	// Samples are the videos the import's scan skipped as samples, each
	// with the stat identity (inode, size, modification time) of the file
	// the scan classified: only a video recorded here, still that file, is
	// left behind by design. A video in the download the import
	// neither imported nor recorded keeps it, however it would be judged
	// now.
	Samples map[string]fileIdentity `json:"samples,omitempty"`
	// Receipts are videos the job's import committed without a placement,
	// by source: a video the library already held as a hard link of the
	// source, and the videos an import recorded before download jobs
	// (migration 016). Each is proof as a placement is.
	Receipts map[string]episodeReceipt `json:"receipts,omitempty"`
}

// episodeReceipt is a video an import committed without placing it.
type episodeReceipt struct {
	EpisodeFileID int64        `json:"episodeFileId"`
	EpisodeIDs    []int64      `json:"episodeIds"`
	Destination   string       `json:"destination"`
	Identity      fileIdentity `json:"identity"`
}

// episodeTargets records where a plan's EpisodeIDs came from. Only the grab's
// targets can prove a whole download imported: release titles and files can
// name a subset when the episode catalog is incomplete.
type episodeTargets string

const (
	episodeTargetsGrabbed  episodeTargets = "grabbed"
	episodeTargetsRelease  episodeTargets = "release"
	episodeTargetsInferred episodeTargets = "inferred"
)

func (t episodeTargets) provesWholeDownload() bool {
	return t == episodeTargetsGrabbed
}

func episodeIDsForImport(episodes []domain.Episode) []int64 {
	ids := make([]int64, 0, len(episodes))
	for _, ep := range episodes {
		ids = append(ids, ep.ID)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func decodeEpisodePlan(raw string) (episodeImportPlan, error) {
	var plan episodeImportPlan
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		return plan, fmt.Errorf("decode episode import plan: %w", err)
	}
	return plan, nil
}

// episodeJob is what a job's import has done so far.
type episodeJob struct {
	job    sqlc.DownloadJob
	plan   episodeImportPlan
	places []fsjournal.JobPlace
}

func loadEpisodeJob(ctx context.Context, q *sqlc.Queries, jobID int64) (episodeJob, error) {
	job, err := q.GetDownloadJob(ctx, jobID)
	if err != nil {
		return episodeJob{}, fmt.Errorf("read download job %d: %w", jobID, err)
	}
	plan, err := decodeEpisodePlan(job.PlanJson)
	if err != nil {
		return episodeJob{}, fmt.Errorf("download job %d: %w", jobID, err)
	}
	places, err := fsjournal.JobPlaces(ctx, q, jobID)
	if err != nil {
		return episodeJob{}, fmt.Errorf("list download job %d placements: %w", jobID, err)
	}
	return episodeJob{job: job, plan: plan, places: places}, nil
}

// committed maps each source the job committed, by a placement or a legacy
// receipt, to its episodes.
func (e episodeJob) committed() map[string][]int64 {
	out := make(map[string][]int64)
	for src, r := range e.plan.Receipts {
		out[filepath.Clean(src)] = r.EpisodeIDs
	}
	for _, p := range e.places {
		src := filepath.Clean(p.Src)
		if ids, ok := e.plan.Videos[src]; ok {
			out[src] = ids
		}
	}
	return out
}

// standingImport is a video the job's import took whose library file still
// stands.
type standingImport struct {
	episodes []int64
	fileID   int64
	dest     string
}

// standingImports are the sources the job's import took, by a placement, a
// receipt, or as already at their destination, whose library file still
// stands: catalogued, on disk, and linked to every episode recorded for it.
// A file deleted since no longer counts, so a retry imports its source
// again and the job does not complete without it. A source placed again
// counts by its latest placement.
func (e episodeJob) standingImports(ctx context.Context, q *sqlc.Queries) (map[string]standingImport, error) {
	out := make(map[string]standingImport)
	if !e.job.SeriesID.Valid {
		return out, nil
	}
	seriesID := e.job.SeriesID.Int64
	series, err := q.GetSeries(ctx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("read series %d: %w", seriesID, err)
	}
	files, err := q.ListEpisodeFilesBySeries(ctx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("list episode files: %w", err)
	}
	episodes, err := q.ListEpisodesBySeries(ctx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("list episodes: %w", err)
	}
	linkedTo := make(map[int64]int64, len(episodes))
	for _, ep := range episodes {
		if ep.EpisodeFileID.Valid {
			linkedTo[ep.ID] = ep.EpisodeFileID.Int64
		}
	}
	pathOf := make(map[int64]string, len(files))
	idAt := make(map[string]int64, len(files))
	for _, f := range files {
		if path, err := storedRowPathChecked(f.Path, f.RelativePath, series.Path); err == nil {
			pathOf[f.ID], idAt[path] = path, f.ID
		}
	}
	stands := func(fileID int64, ids []int64) (string, bool) {
		path, ok := pathOf[fileID]
		if !ok || len(ids) == 0 {
			return "", false
		}
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			return "", false
		}
		for _, id := range ids {
			if linkedTo[id] != fileID {
				return "", false
			}
		}
		return path, true
	}
	for src, r := range e.plan.Receipts {
		if path, ok := stands(r.EpisodeFileID, r.EpisodeIDs); ok && path == filepath.Clean(r.Destination) {
			out[filepath.Clean(src)] = standingImport{episodes: r.EpisodeIDs, fileID: r.EpisodeFileID, dest: path}
		}
	}
	for src, fileID := range e.plan.Present {
		ids := e.plan.Videos[filepath.Clean(src)]
		if path, ok := stands(fileID, ids); ok {
			out[filepath.Clean(src)] = standingImport{episodes: ids, fileID: fileID, dest: path}
		}
	}
	for _, p := range e.places {
		src := filepath.Clean(p.Src)
		ids, ok := e.plan.Videos[src]
		if !ok {
			continue
		}
		fileID := idAt[filepath.Clean(p.Dst)]
		if path, ok := stands(fileID, ids); ok {
			out[src] = standingImport{episodes: ids, fileID: fileID, dest: path}
		} else {
			delete(out, src)
		}
	}
	return out, nil
}

// outstanding is what keeps the job from being imported: the targeted
// episodes no standing import holds (all of them, as 0, when nothing was
// planned), and the planned videos still in the download that the import
// neither took nor recorded as matching no episode. A planned video no
// longer in the download holds nothing to lose.
func (e episodeJob) outstanding(ctx context.Context, q *sqlc.Queries) ([]int64, []string, error) {
	if e.plan.SourceRoot == "" || len(e.plan.EpisodeIDs) == 0 {
		return []int64{0}, nil, nil
	}
	standing, err := e.standingImports(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	imported := make(map[int64]struct{})
	for _, s := range standing {
		for _, id := range s.episodes {
			imported[id] = struct{}{}
		}
	}
	var episodes []int64
	for _, id := range e.plan.EpisodeIDs {
		if _, ok := imported[id]; !ok {
			episodes = append(episodes, id)
		}
	}
	var sources []string
	for _, src := range slices.Sorted(maps.Keys(e.plan.Videos)) {
		if _, ok := standing[src]; ok || slices.Contains(e.plan.Unmatched, src) {
			continue
		}
		if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, nil, err
		}
		sources = append(sources, src)
	}
	return episodes, sources, nil
}

// recordEpisodePlan freezes the job's import plan on its first attempt. A
// retry keeps the first plan, which it must agree with, and adds subtitles
// it could not install. The first plan of grabbed targets records the
// download's contents, so a removal can tell what was added since.
func (imp *Importer) recordEpisodePlan(ctx context.Context, jobID int64, plan episodeImportPlan, now time.Time) error {
	if jobID <= 0 || len(plan.Videos) == 0 {
		return nil
	}
	prior, err := loadEpisodeJob(ctx, imp.store.ReadQueries(), jobID)
	if err != nil {
		return err
	}
	if prior.plan.SourceRoot == "" && plan.Targets.provesWholeDownload() && plan.ClientTitle != "" {
		if plan.Inventory, err = recordSourceInventory(ctx, plan.SourceRoot); err != nil {
			return err
		}
	}
	return imp.store.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		cur, err := loadEpisodeJob(ctx, q, jobID)
		if err != nil {
			return err
		}
		next := cur.plan
		if next.SourceRoot == "" {
			next = plan
			next.Receipts, next.Present = cur.plan.Receipts, cur.plan.Present
		} else {
			if next.SourceRoot != plan.SourceRoot {
				return fmt.Errorf("download job %d changed source root", jobID)
			}
			if err := next.checkRetry(cur.committed(), plan.Videos); err != nil {
				return fmt.Errorf("download job %d: %w", jobID, err)
			}
			// A source a retry newly sees or matches may be imported, so it
			// joins the plan's videos; the targets the plan froze, and the
			// episodes of a video it already knew, stay as they were.
			next.Videos = maps.Clone(next.Videos)
			if next.Videos == nil {
				next.Videos = make(map[string][]int64, len(plan.Videos))
			}
			for src, ids := range plan.Videos {
				if _, known := next.Videos[src]; !known {
					next.Videos[src] = ids
				}
			}
			// A subtitle a retry cannot install keeps the download as one
			// the first attempt could not install does, and so does a video
			// it no longer matches to any episode: both are recorded before
			// anything of the retry commits.
			next.Unplaced = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(next.Unplaced), plan.Unplaced...))))
			next.Unmatched = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(next.Unmatched), plan.Unmatched...))))
			// A sample a retry's scan skipped is recorded as that scan saw
			// it.
			if len(plan.Samples) > 0 {
				next.Samples = maps.Clone(next.Samples)
				if next.Samples == nil {
					next.Samples = make(map[string]fileIdentity, len(plan.Samples))
				}
				maps.Copy(next.Samples, plan.Samples)
			}
		}
		return writeEpisodePlan(ctx, q, cur, next, now)
	})
}

// recordEpisodePresent adds videos found already at their destination.
func (imp *Importer) recordEpisodePresent(ctx context.Context, jobID int64, present map[string]int64, now time.Time) error {
	if jobID <= 0 || len(present) == 0 {
		return nil
	}
	return imp.store.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		cur, err := loadEpisodeJob(ctx, q, jobID)
		if err != nil || cur.plan.SourceRoot == "" {
			return err
		}
		next := cur.plan
		next.Present = maps.Clone(next.Present)
		if next.Present == nil {
			next.Present = make(map[string]int64, len(present))
		}
		for src, fileID := range present {
			next.Present[filepath.Clean(src)] = fileID
		}
		return writeEpisodePlan(ctx, q, cur, next, now)
	})
}

func writeEpisodePlan(ctx context.Context, q *sqlc.Queries, cur episodeJob, next episodeImportPlan, now time.Time) error {
	payload, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("encode episode import plan: %w", err)
	}
	if string(payload) == cur.job.PlanJson {
		return nil
	}
	return jobs.SetPlan(ctx, q, cur.job.ID, string(payload), now)
}

func (plan episodeImportPlan) checkRetry(committed, videos map[string][]int64) error {
	known := maps.Clone(plan.Videos)
	if known == nil {
		known = make(map[string][]int64)
	}
	maps.Copy(known, committed)

	assigned := make(map[int64]string)
	for path, ids := range known {
		for _, id := range ids {
			assigned[id] = path
		}
	}
	for path, ids := range videos {
		if prior, matched := known[path]; matched && !slices.Equal(prior, ids) {
			return fmt.Errorf("video %q no longer matches its recorded episodes", path)
		}
		// A newly visible or newly matched source may be imported. It does
		// not rewrite the original intent or prove whole-pack completion.
		for _, id := range ids {
			if owner := assigned[id]; owner != "" && owner != path {
				return fmt.Errorf("video %q and %q both target episode %d", owner, path, id)
			}
			assigned[id] = path
		}
	}
	return nil
}

// recordReceipt records, inside the commit of the group that catalogued it,
// a video the job imported without placing it.
func recordReceipt(ctx context.Context, q *sqlc.Queries, jobID int64, src string, receipt episodeReceipt, now time.Time) error {
	cur, err := loadEpisodeJob(ctx, q, jobID)
	if err != nil || cur.plan.SourceRoot == "" {
		return err
	}
	next := cur.plan
	next.Receipts = maps.Clone(next.Receipts)
	if next.Receipts == nil {
		next.Receipts = make(map[string]episodeReceipt, 1)
	}
	next.Receipts[filepath.Clean(src)] = receipt
	return writeEpisodePlan(ctx, q, cur, next, now)
}

// importedWhenComplete moves the job to imported, inside the commit of one
// of its groups, once nothing is outstanding: every episode its plan
// targets is imported, and so is every planned video still in the
// download, unless it matches no episode now. A job that is not importing
// is left as it is.
func importedWhenComplete(ctx context.Context, q *sqlc.Queries, jobID int64, now time.Time) error {
	e, err := loadEpisodeJob(ctx, q, jobID)
	if err != nil {
		return err
	}
	if domain.DownloadJobState(e.job.State) != domain.DownloadJobImporting {
		return nil
	}
	episodes, sources, err := e.outstanding(ctx, q)
	if err != nil || len(episodes) > 0 || len(sources) > 0 {
		return err
	}
	_, err = jobs.Transition(ctx, q, jobID, domain.DownloadJobImportCommitted, "", now)
	return err
}

// ErrEpisodesNotImported means a download job's import has not taken every
// episode it targets.
var ErrEpisodesNotImported = errors.New("the download did not import every episode it targets")

// FinishEpisodeJob moves an importing job to imported when its import took
// every targeted episode, as the commit of its last group does; an import
// whose last videos were already in place committed nothing to do it.
// ErrEpisodesNotImported names the episodes it has not taken.
func (imp *Importer) FinishEpisodeJob(ctx context.Context, jobID int64) error {
	var missing []int64
	var sources []string
	err := imp.store.WithDurableTx(ctx, func(q *sqlc.Queries) error {
		e, err := loadEpisodeJob(ctx, q, jobID)
		if err != nil {
			return err
		}
		switch domain.DownloadJobState(e.job.State) {
		case domain.DownloadJobImported, domain.DownloadJobRemovalAuthorised:
			return nil
		case domain.DownloadJobImporting:
		default:
			return fmt.Errorf("download job %d is %s, not importing", jobID, e.job.State)
		}
		if missing, sources, err = e.outstanding(ctx, q); err != nil || len(missing) > 0 || len(sources) > 0 {
			return err
		}
		_, err = jobs.Transition(ctx, q, jobID, domain.DownloadJobImportCommitted, "", imp.cfg.Clock().UTC())
		return err
	})
	if err != nil {
		return err
	}
	if len(missing) == 1 && missing[0] == 0 {
		return fmt.Errorf("%w: nothing was planned", ErrEpisodesNotImported)
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: episodes %v", ErrEpisodesNotImported, missing)
	}
	if len(sources) > 0 {
		return fmt.Errorf("%w: %q is planned and still in the download", ErrEpisodesNotImported, sources)
	}
	return nil
}

// SettleSeries finishes the series' unfinished file journal groups, as an
// import of it does first. The caller holds the series' lock; allowedDirs are
// the download directories the groups may change files in.
func (imp *Importer) SettleSeries(ctx context.Context, lock *fsjournal.MediaLock, allowedDirs []string) error {
	if lock.Media().Type != fsjournal.MediaSeries {
		return fmt.Errorf("settle series under the lock of %s", lock.Media())
	}
	roots, err := imp.effectiveRootFolders(ctx)
	if err != nil {
		return err
	}
	if len(allowedDirs) == 0 {
		allowedDirs = imp.cfg.AllowedDownloadDirs
	}
	if settled, err := imp.journal(roots, allowedDirs).Settle(ctx, lock); err != nil {
		return settleFailed(settled, err)
	}
	return nil
}

// SettleMovie finishes the movie's unfinished file journal groups, as an
// import of it does first. The caller holds the movie's lock; allowedDirs are
// the download directories the groups may change files in.
func (imp *Importer) SettleMovie(ctx context.Context, lock *fsjournal.MediaLock, allowedDirs []string) error {
	if lock.Media().Type != fsjournal.MediaMovie {
		return fmt.Errorf("settle movie under the lock of %s", lock.Media())
	}
	roots, err := imp.effectiveRootFolders(ctx)
	if err != nil {
		return err
	}
	if len(allowedDirs) == 0 {
		allowedDirs = imp.cfg.AllowedDownloadDirs
	}
	if settled, err := imp.journal(roots, allowedDirs).Settle(ctx, lock); err != nil {
		return settleFailed(settled, err)
	}
	return nil
}

// ErrEpisodeDownloadUnproven means nothing proves a TV download's import as
// a whole. Such downloads are never removed automatically.
var ErrEpisodeDownloadUnproven = errors.New("no import record proves the whole download imported")

// ErrEpisodeVideoChanged means an imported video no longer matches its record.
var ErrEpisodeVideoChanged = errors.New("imported video no longer matches its import record")

var errVideoUnbound = errors.New("import record does not name an installed video")

// EpisodeRemoval is what ProveEpisodeDownload proves a download job's
// removal for.
type EpisodeRemoval struct {
	JobID    int64
	SeriesID int64
	// SeriesDir is the series' library folder.
	SeriesDir string
	// Source is the folder the client would delete, resolved as the import
	// resolved it.
	Source string
	// ClientTitle is the title the client reports now.
	ClientTitle string
	// ForMark proves the import whole for telling the client it finished,
	// not for deleting the download: the plan's episodes may be named by
	// the release title or its files, not only by a grab, and a plan with
	// no inventory (an external download's) is not checked for videos
	// added or changed since. Everything else is proven as for a removal.
	ForMark bool
}

// ProveEpisodeDownload proves, for a caller holding the series' lock, that
// a TV download job's import as a whole still stands, so the client may
// delete the download: the plan came from the grab and its title is the
// client's now; every targeted episode has a video the job placed (or an
// import recorded before jobs), still catalogued, linked and unchanged; no
// file operation of the series is unfinished and nothing refused is left
// in the download; no video it matched to no episode and no subtitle it
// could not install is still there, unless a retry imported it; the
// client reports the imported folder; and every video left in it is one the
// import saw. The caller then re-lists the client and removes the item
// while still holding the lock.
func (imp *Importer) ProveEpisodeDownload(ctx context.Context, lock *fsjournal.MediaLock, r EpisodeRemoval) error {
	if r.SeriesID <= 0 || lock.Media() != fsjournal.Series(r.SeriesID) {
		return ErrEpisodeDownloadUnproven
	}
	q := imp.store.ReadQueries()
	e, err := loadEpisodeJob(ctx, q, r.JobID)
	if err != nil {
		return err
	}
	plan := e.plan
	targeted := plan.Targets.provesWholeDownload() ||
		r.ForMark && (plan.Targets == episodeTargetsRelease || plan.Targets == episodeTargetsInferred)
	if !targeted || len(plan.EpisodeIDs) == 0 || len(plan.Inventory) == 0 && !r.ForMark ||
		plan.ClientTitle == "" || plan.ClientTitle != strings.TrimSpace(r.ClientTitle) {
		return ErrEpisodeDownloadUnproven
	}
	proofs := make(videoProofs)
	var installed []string
	imported := make(map[int64]struct{}, len(plan.EpisodeIDs))
	proven := make(map[string]episodeVideoBinding)
	verify := func(src string, binding *episodeVideoBinding) error {
		if err := proofs.verify(ctx, imp.store, r.SeriesDir, binding); err != nil {
			if errors.Is(err, errVideoUnbound) {
				return fmt.Errorf("%w: %q imported from %q: %s", ErrEpisodeVideoChanged, binding.Destination, src,
					strings.TrimPrefix(err.Error(), errVideoUnbound.Error()+": "))
			}
			return fmt.Errorf("verify video imported from %q: %w", src, err)
		}
		installed = append(installed, binding.Destination)
		for _, id := range binding.EpisodeIDs {
			imported[id] = struct{}{}
		}
		proven[filepath.Clean(src)] = *binding
		return nil
	}
	// A source placed again, after the file of its earlier placement went,
	// is proven by its latest placement.
	latest := make(map[string]fsjournal.JobPlace, len(e.places))
	for _, p := range e.places {
		latest[filepath.Clean(p.Src)] = p
	}
	for _, src := range slices.Sorted(maps.Keys(plan.Receipts)) {
		receipt := plan.Receipts[src]
		if _, placed := latest[filepath.Clean(src)]; placed {
			continue
		}
		if err := verify(src, &episodeVideoBinding{
			SeriesID: r.SeriesID, FileID: receipt.EpisodeFileID, EpisodeIDs: receipt.EpisodeIDs,
			Destination: receipt.Destination, Identity: receipt.Identity,
		}); err != nil {
			return err
		}
	}
	files, err := q.ListEpisodeFilesBySeries(ctx, r.SeriesID)
	if err != nil {
		return fmt.Errorf("list episode files: %w", err)
	}
	for _, src := range slices.Sorted(maps.Keys(latest)) {
		p := latest[src]
		episodes, ok := plan.Videos[src]
		if !ok {
			continue
		}
		var fileID int64
		for _, f := range files {
			if path, err := storedRowPathChecked(f.Path, f.RelativePath, r.SeriesDir); err == nil && path == filepath.Clean(p.Dst) {
				fileID = f.ID
			}
		}
		if fileID == 0 {
			return fmt.Errorf("%w: %q imported from %q is no longer catalogued", ErrEpisodeVideoChanged, p.Dst, p.Src)
		}
		if err := verify(p.Src, &episodeVideoBinding{
			SeriesID: r.SeriesID, FileID: fileID, EpisodeIDs: episodes, Destination: filepath.Clean(p.Dst), Identity: fileIdentity(p.DstID),
			placed: true,
		}); err != nil {
			return err
		}
	}
	for _, id := range plan.EpisodeIDs {
		if _, ok := imported[id]; !ok {
			// A video that was already in place, or an earlier
			// generation's import, may hold it, but proves nothing here.
			return fmt.Errorf("%w: grabbed episode %d has no import of this download", ErrEpisodeDownloadUnproven, id)
		}
	}
	if open, err := fsjournal.HasOpenOps(ctx, q, fsjournal.Series(r.SeriesID)); err != nil {
		return fmt.Errorf("check unfinished file operations: %w", err)
	} else if open {
		return errors.New("file operations of this series are unfinished")
	}
	if err := keptInDownload(ctx, q, r.SeriesID, plan.SourceRoot, installed); err != nil {
		return err
	}
	for _, path := range plan.Unplaced {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		// A retry may have installed it after all.
		p, placed := latest[filepath.Clean(path)]
		if ok, err := installedByJob(ctx, p, r.SeriesDir, filepath.Clean(path), info); err != nil {
			return err
		} else if !placed || !ok {
			return fmt.Errorf("%q matched an episode but could not be installed beside it; move it out of the download to release the download", path)
		}
	}
	if pending, err := LegacySubtitleTransfersPending(ctx, imp.store, e.job.ClientID, e.job.DownloadID); err != nil {
		return err
	} else if pending {
		return errors.New("a subtitle transfer planned before the file journal is unresolved; see the startup report")
	}
	actions, err := loadPendingCleanupTx(ctx, q, seriesPendingCleanupKey(r.SeriesID))
	if err != nil {
		return err
	}
	for _, action := range actions {
		// Without a client ID an action may still belong to this download.
		sameClient := action.DownloadClientID == nil || *action.DownloadClientID == e.job.ClientID
		if sameClient && strings.EqualFold(strings.TrimSpace(action.DownloadID), e.job.DownloadID) {
			return fmt.Errorf("cleanup for %q is still pending", action.Path)
		}
	}
	if filepath.Clean(r.Source) != plan.SourceRoot {
		return fmt.Errorf("%w: the client now reports %q, not the imported %q", ErrEpisodeDownloadUnproven, r.Source, plan.SourceRoot)
	}
	current, err := sourceVideoInventory(plan.SourceRoot)
	if err != nil {
		return err
	}
	// The library file must be a name the client's removal leaves: one
	// inside the download, as a series folder that is the download folder
	// holds it, goes with the download. Only a download path still there
	// is checked, so a download a move took entirely needs no root.
	// The download's directories are listed once for the whole proof, and
	// each library file is checked once.
	var scope *downloadScope
	survived := make(map[string]bool)
	survives := func(path, dest string) error {
		if survived[filepath.Clean(dest)] {
			return nil
		}
		if scope == nil {
			rootInfo, err := os.Stat(plan.SourceRoot)
			if err != nil {
				return fmt.Errorf("inspect download %q: %w", plan.SourceRoot, err)
			}
			scope = &downloadScope{source: plan.SourceRoot, info: rootInfo}
		}
		if outside, err := scope.leaves(dest); err != nil {
			return fmt.Errorf("verify download video %q: %w", path, err)
		} else if !outside {
			return fmt.Errorf("%w: the library file %q of %q is inside the download", ErrEpisodeDownloadUnproven, dest, path)
		}
		survived[filepath.Clean(dest)] = true
		return nil
	}
	for _, path := range plan.Unmatched {
		path = filepath.Clean(path)
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		// A retry may have matched it, and its import is proven above; what
		// is there now must still be that video, whose bytes are checked
		// below, not a directory or another file in its place.
		binding, matched := proven[path]
		if _, video := current[path]; !matched || !video {
			return fmt.Errorf("%q matched no episode and was not imported; move it out of the download to release the download", path)
		}
		if err := survives(path, binding.Destination); err != nil {
			return err
		}
	}
	standing, err := e.standingImports(ctx, q)
	if err != nil {
		return err
	}
	if r.ForMark && len(plan.Inventory) == 0 {
		// An external download's plan records no inventory, so the
		// download is checked as it is now: every video in it is one this
		// job imported, still the library copy its import proved.
		return provenAsItIs(ctx, r.SeriesDir, plan, current, proven, standing, survives)
	}
	for path, info := range current {
		// Recorded videos may be gone after a move; any other video, or
		// different bytes at a recorded path, is not what the import saw.
		recorded, ok := plan.Inventory[path]
		if !ok {
			return fmt.Errorf("%w: %q was added after the import", ErrEpisodeDownloadUnproven, path)
		}
		same, err := recorded.matchesFile(ctx, path, info)
		if err != nil {
			return fmt.Errorf("verify download video %q: %w", path, err)
		}
		if !same {
			return fmt.Errorf("%w: %q changed after the import", ErrEpisodeDownloadUnproven, path)
		}
		// Unchanged bytes are not an import: a video the plan meant to
		// import that is still here must be the library copy its placement
		// or receipt proved or, already in place, the catalogued and linked
		// episode file itself.
		if _, planned := plan.Videos[path]; !planned {
			continue
		}
		var dest string
		var installed fileIdentity
		if binding, ok := proven[path]; ok {
			dest, installed = binding.Destination, binding.Identity
		} else if s, ok := standing[path]; ok {
			if _, present := plan.Present[path]; !present {
				return fmt.Errorf("%w: %q was planned and has no import in the library", ErrEpisodeDownloadUnproven, path)
			}
			dest = s.dest
		} else {
			return fmt.Errorf("%w: %q was planned and has no import in the library", ErrEpisodeDownloadUnproven, path)
		}
		if err := survives(path, dest); err != nil {
			return err
		}
		if same, err = sameVideo(ctx, r.SeriesDir, path, info, recorded.ContentHash, dest, installed); err != nil {
			return fmt.Errorf("verify download video %q: %w", path, err)
		}
		if !same {
			return fmt.Errorf("%w: %q is not the file the library holds at %q", ErrEpisodeDownloadUnproven, path, dest)
		}
	}
	return nil
}

// provenAsItIs proves, for a mark, a download whose plan recorded no
// inventory: each video in it now (current) is a video the job imported,
// proven by its placement or receipt (proven), or one the library already
// held as this episode's file (standing, for a video planned as present),
// and is still that library copy, the same file or, for a copy, the same
// bytes. A video nothing imported is passed over only when the import
// recorded skipping it as a sample (plan.Samples) and it is still that
// file; nothing is judged anew, so a setting changed since cannot change
// the outcome. Any other video, one put at an imported video's or a
// recorded sample's path since among them, refuses the mark.
func provenAsItIs(ctx context.Context, seriesDir string, plan episodeImportPlan, current map[string]os.FileInfo,
	proven map[string]episodeVideoBinding, standing map[string]standingImport, survives func(path, dest string) error) error {
	for _, path := range slices.Sorted(maps.Keys(current)) {
		info := current[path]
		var dest string
		var installed fileIdentity
		if binding, ok := proven[path]; ok {
			dest, installed = binding.Destination, binding.Identity
		} else if s, ok := standing[path]; ok {
			if _, present := plan.Present[path]; !present {
				return fmt.Errorf("%w: %q was planned and has no import in the library", ErrEpisodeDownloadUnproven, path)
			}
			dest = s.dest
		} else {
			if recorded, ok := plan.Samples[path]; ok {
				// Still the file the scan classified: the same inode, size
				// and modification time, as the file journal pins it.
				if recorded.SysID != "" && fsjournal.Identity(recorded).Describes(info) {
					continue
				}
				return fmt.Errorf("%w: %q is not the sample the import skipped", ErrEpisodeDownloadUnproven, path)
			}
			return fmt.Errorf("%w: %q has no import of this download", ErrEpisodeDownloadUnproven, path)
		}
		if err := survives(path, dest); err != nil {
			return err
		}
		// A link of the library file is proven without reading it; a copy
		// by the bytes it holds now.
		same, err := sameVideo(ctx, seriesDir, path, info, "", dest, installed)
		if err == nil && !same && strings.HasPrefix(installed.ContentHash, fileIdentityFullHashPrefix) {
			// Read only when the library copy's bytes are known to compare
			// with: otherwise no read could prove it, and none is made.
			var now fileIdentity
			if now, err = captureFileIdentityFromSnapshot(ctx, path, info); err == nil {
				same, err = sameVideo(ctx, seriesDir, path, info, now.ContentHash, dest, installed)
			}
		}
		if err != nil {
			return fmt.Errorf("verify download video %q: %w", path, err)
		}
		if !same {
			return fmt.Errorf("%w: %q is not the file the library holds at %q", ErrEpisodeDownloadUnproven, path, dest)
		}
	}
	return nil
}

// installedByJob reports whether the download file at path, described by
// info, is what p, the job's latest committed placement of it, installed, and
// the library still holds it there: the same file, or the same bytes.
func installedByJob(ctx context.Context, p fsjournal.JobPlace, seriesDir, path string, info fs.FileInfo) (bool, error) {
	if filepath.Clean(p.Src) != path {
		return false, nil
	}
	dest, err := ensureContainedNonSymlinkLeaf(seriesDir, p.Dst)
	if err != nil {
		return false, nil //nolint:nilerr // a placement outside the series folder is no proof
	}
	dinfo, err := os.Lstat(dest)
	if err != nil || !p.DstID.Describes(dinfo) {
		return false, nil //nolint:nilerr // a library file gone or changed is no proof
	}
	if os.SameFile(info, dinfo) {
		return true, nil
	}
	if ok, err := p.DstID.HoldsContent(ctx, dest, dinfo); err != nil || !ok {
		return false, err
	}
	return p.DstID.HoldsContent(ctx, path, info)
}

// sameVideo reports whether the video at src in a download is the library's
// copy at dest: the same regular file, or, when the library copy's recorded
// identity carries a full digest, a file with that digest. The library copy
// must be a regular file inside the series folder with no symlink at its
// leaf: a link back into the download holds nothing once the download goes.
// srcDigest is the digest src was just verified to hold as srcInfo
// describes it, so src is not read again.
func sameVideo(ctx context.Context, seriesDir, src string, srcInfo os.FileInfo, srcDigest, dest string, recorded fileIdentity) (bool, error) {
	if srcInfo == nil || !srcInfo.Mode().IsRegular() {
		return false, nil
	}
	contained, err := ensureContainedNonSymlinkLeaf(seriesDir, dest)
	if err != nil {
		return false, nil //nolint:nilerr // a library copy outside the series or behind a symlink is not proof
	}
	destInfo, err := os.Lstat(contained)
	if err != nil || !destInfo.Mode().IsRegular() {
		return false, nil //nolint:nilerr // a missing or irregular library copy is not proof
	}
	if os.SameFile(srcInfo, destInfo) {
		return true, nil
	}
	if !strings.HasPrefix(recorded.ContentHash, fileIdentityFullHashPrefix) {
		return false, nil
	}
	if srcDigest != recorded.ContentHash {
		return false, nil
	}
	return true, verifyFileSnapshot(src, srcInfo)
}
