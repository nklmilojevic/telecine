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

// importedEpisodes are the episodes the job's import took: committed, or
// already at their destination.
func (e episodeJob) importedEpisodes() map[int64]struct{} {
	ids := make(map[int64]struct{})
	for _, eps := range e.committed() {
		for _, id := range eps {
			ids[id] = struct{}{}
		}
	}
	for src := range e.plan.Present {
		for _, id := range e.plan.Videos[filepath.Clean(src)] {
			ids[id] = struct{}{}
		}
	}
	return ids
}

// missing are the targeted episodes the import has not taken, all of them
// when nothing was planned.
func (e episodeJob) missing() []int64 {
	if e.plan.SourceRoot == "" || len(e.plan.EpisodeIDs) == 0 {
		return []int64{0}
	}
	imported := e.importedEpisodes()
	var out []int64
	for _, id := range e.plan.EpisodeIDs {
		if _, ok := imported[id]; !ok {
			out = append(out, id)
		}
	}
	return out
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
			// the first attempt could not install does.
			next.Unplaced = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(next.Unplaced), plan.Unplaced...))))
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
// of its groups, once every episode its plan targets is imported. A job that
// is not importing is left as it is.
func importedWhenComplete(ctx context.Context, q *sqlc.Queries, jobID int64, now time.Time) error {
	e, err := loadEpisodeJob(ctx, q, jobID)
	if err != nil {
		return err
	}
	if domain.DownloadJobState(e.job.State) != domain.DownloadJobImporting || len(e.missing()) > 0 {
		return nil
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
		if missing = e.missing(); len(missing) > 0 {
			return nil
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
	_, err = imp.journal(roots, allowedDirs).Settle(ctx, lock)
	return err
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
}

// ProveEpisodeDownload proves, for a caller holding the series' lock, that
// a TV download job's import as a whole still stands, so the client may
// delete the download: the plan came from the grab and its title is the
// client's now; every targeted episode has a video the job placed (or an
// import recorded before jobs), still catalogued, linked and unchanged; no
// file operation of the series is unfinished and nothing refused is left
// in the download; no video it matched to no episode and no subtitle it
// could not install is still there; the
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
	if !plan.Targets.provesWholeDownload() || len(plan.EpisodeIDs) == 0 || len(plan.Inventory) == 0 ||
		plan.ClientTitle == "" || plan.ClientTitle != strings.TrimSpace(r.ClientTitle) {
		return ErrEpisodeDownloadUnproven
	}
	proofs := make(videoProofs)
	var installed []string
	imported := make(map[int64]struct{}, len(plan.EpisodeIDs))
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
		return nil
	}
	for src, receipt := range plan.Receipts {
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
	for _, p := range e.places {
		episodes, ok := plan.Videos[filepath.Clean(p.Src)]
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
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%q matched an episode but could not be installed beside it; move it out of the download to release the download", path)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	for _, path := range plan.Unmatched {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%q matched no episode and was not imported; move it out of the download to release the download", path)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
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
	}
	return nil
}
