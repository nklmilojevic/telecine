package crashtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// offerDownloading writes r's files and makes the client report it still
// downloading, part way through.
func offerDownloading(w *World, r release, category string) error {
	if err := r.write(w); err != nil {
		return err
	}
	added := w.Now.Add(r.addedAt)
	left := 30 * time.Minute
	w.Client.SetItems(download.DownloadItem{
		DownloadID: r.id, Title: r.title, Category: category, Protocol: w.Client.Protocol(),
		Status: download.ItemStatusDownloading, OutputPath: r.dir(w), AddedAt: &added,
		TotalSize: 1000, RemainingSize: 600, RemainingTime: &left, ClientStatus: "downloading",
		ClientStatusDetail: "3 of 5 pieces",
	})
	return nil
}

// keptInClient is the postcondition of a download that must stay: the
// client still lists it and its files are all there.
func keptInClient(r release) verifyFunc {
	return func(ctx context.Context, w *World, _ *store.Store, _ *Step) ([]Problem, error) {
		items, err := w.Client.GetItems(ctx)
		if err != nil {
			return nil, err
		}
		var problems []Problem
		if !slices.ContainsFunc(items, func(it download.DownloadItem) bool { return strings.EqualFold(it.DownloadID, r.id) }) {
			problems = append(problems, Problem{"kept " + r.id, "no longer listed by the client"})
		}
		for name, content := range r.videos {
			if b, err := os.ReadFile(filepath.Join(r.dir(w), name)); err != nil || string(b) != content {
				problems = append(problems, Problem{"kept " + name, fmt.Sprintf("not in the download: %v", err)})
			}
		}
		return problems, nil
	}
}

// swappedMarker records, in the world's directory, that the client reused
// the download's id while Telecine was down, and the generation it then
// reported. Replays of one scenario run in parallel, each in its own
// world, so the world is where it is kept.
const swappedMarker = "client-reused-id"

// swapWhenAuthorised reuses old's id for next while Telecine is down, but
// only if the crash came after old's removal was authorised and before it
// finished: the client replaced the item Telecine was about to remove. A
// crash at old's client removal must be such a crash: the authorisation is
// durable before any removal.
func swapWhenAuthorised(old, next release, category string) func(context.Context, *World) error {
	return func(ctx context.Context, w *World) error {
		atRemoval := w.CrashedAt != nil && w.CrashedAt.Kind == StepClientRemove && strings.EqualFold(w.CrashedAt.Detail, old.id)
		var authorised bool
		if err := w.Store.ReaderDB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM download_jobs
			WHERE download_id = ? AND state = 'removal_authorised')`, strings.ToUpper(old.id)).Scan(&authorised); err != nil {
			return err
		}
		if !authorised {
			if atRemoval {
				return fmt.Errorf("stopped at the removal of %s, whose removal is not authorised", old.id)
			}
			return nil
		}
		items, err := w.Client.GetItems(ctx)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(items, func(it download.DownloadItem) bool { return strings.EqualFold(it.DownloadID, old.id) }) {
			if atRemoval {
				return fmt.Errorf("stopped at the removal of %s, which the client no longer lists", old.id)
			}
			return nil
		}
		w.Now = w.Now.Add(generationGap)
		if err := next.offer(w, category, true); err != nil {
			return err
		}
		items, err = w.Client.GetItems(ctx)
		if err != nil {
			return fmt.Errorf("list the client after the swap: %w", err)
		}
		if len(items) != 1 {
			return fmt.Errorf("after the swap the client lists %d items, want 1: %v", len(items), items)
		}
		gen := download.Generation(w.Client.cfg.Kind, items[0])
		return os.WriteFile(filepath.Join(w.Dir, swappedMarker), []byte(gen), 0o600)
	}
}

// stillListed is the postcondition of a swapped-in item nothing grabbed:
// the client still lists it, with the id, title and generation of the swap.
// Its files are not checked: a Usenet import moves them.
func stillListed(r release) verifyFunc {
	return func(ctx context.Context, w *World, _ *store.Store, _ *Step) ([]Problem, error) {
		gen, err := os.ReadFile(filepath.Join(w.Dir, swappedMarker))
		if err != nil {
			return nil, err
		}
		items, err := w.Client.GetItems(ctx)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(items, func(it download.DownloadItem) bool {
			return strings.EqualFold(it.DownloadID, r.id) && it.Title == r.title && download.Generation(w.Client.cfg.Kind, it) == string(gen)
		}) {
			return []Problem{{"kept " + r.id, fmt.Sprintf("the client lists %v, not %s at generation %s", items, r.title, gen)}}, nil
		}
		return nil, nil
	}
}

// reusedOnlyIfSwapped is the postcondition of swapWhenAuthorised's scenario:
// whichever release the client ended up with is imported and removed.
func reusedOnlyIfSwapped(old, next release) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		r := old
		if _, err := os.Stat(filepath.Join(w.Dir, swappedMarker)); err == nil {
			r = next
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return all(imported(r), removedFromClient(r))(ctx, w, st, crashedAt)
	}
}

const (
	queueBeforeFile     = "queue-before.json"
	liveQueueBeforeFile = "live-queue-before.json"
)

// pollAndSnapshotQueue polls and keeps the queue serving shows then, which
// must hold the one download with the progress offerDownloading reports.
func pollAndSnapshotQueue(ctx context.Context, w *World, svc *scheduler.Service) error {
	if err := poll(ctx, svc); err != nil {
		return err
	}
	snap, err := w.QueueSnapshot(ctx, w.Store, svc)
	if err != nil {
		return err
	}
	live, err := w.LiveQueueSnapshot(ctx, w.Store, svc)
	if err != nil {
		return err
	}
	records := slices.Concat(live.Movies, live.TV)
	if len(records) != 1 {
		return fmt.Errorf("the queue after the poll holds %d records, want 1: %v", len(records), live)
	}
	for field, want := range map[string]any{
		"sizeleft": 600.0, "timeleft": "00:30:00", "estimatedCompletionTime": w.Now.Add(30 * time.Minute).UTC().Format(time.RFC3339),
		"clientStatus": "downloading", "clientStatusDetail": "3 of 5 pieces",
	} {
		if got := records[0][field]; got != want {
			return fmt.Errorf("the live queue shows %s = %v, want %v", field, got, want)
		}
	}
	for name, v := range map[string]QueueSnapshot{queueBeforeFile: snap, liveQueueBeforeFile: live} {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(w.Dir, name), b, 0o600); err != nil {
			return err
		}
	}
	// One more commit after the poll's: a crash there restarts with the
	// download's job committed.
	return w.Store.WithTx(ctx, func(q *sqlc.Queries) error {
		_, err := q.UpsertSetting(ctx, sqlc.UpsertSettingParams{Key: "crashtest:polled", ValueJson: "{}", UpdatedAt: w.Now.Format(time.RFC3339)})
		return err
	})
}

// readQueue reads a snapshot pollAndSnapshotQueue wrote.
func readQueue(w *World, name string) (QueueSnapshot, error) {
	var q QueueSnapshot
	b, err := os.ReadFile(filepath.Join(w.Dir, name))
	if err != nil {
		return q, err
	}
	err = json.Unmarshal(b, &q)
	return q, err
}

// progressFallbacks reports the records whose progress fields are not the
// fallbacks a queue without client progress shows: what is left is the
// whole size, no time is left or estimated, and the client said nothing.
func progressFallbacks(q QueueSnapshot) []Problem {
	var problems []Problem
	check := func(kind string, records []map[string]any) {
		for _, r := range records {
			if r["sizeleft"] != r["size"] || r["timeleft"] != nil || r["estimatedCompletionTime"] != nil ||
				r["clientStatus"] != nil || r["clientStatusDetail"] != nil {
				problems = append(problems, Problem{"queue after restart", fmt.Sprintf("%s record %v shows progress the client did not report since the restart", kind, r["title"])})
			}
		}
	}
	check("movie", q.Movies)
	check("TV", q.TV)
	return problems
}

// committedJobsFile holds the jobs the crashed process committed, read
// before recovery could change them.
const committedJobsFile = "committed-jobs.json"

// committedJob is what the queue must show of a job the crashed process
// committed: under which media, in which state, and for a series, which
// episodes.
type committedJob struct {
	DownloadID string  `json:"downloadId"`
	MediaType  string  `json:"mediaType"`
	Wire       string  `json:"wire"`
	EpisodeIDs []int64 `json:"episodeIds"`
	// EpisodeID is the primary episode Sonarr's record names: the first
	// the job stored, absent for a job with none.
	EpisodeID *int64 `json:"episodeId,omitempty"`
}

// wireStates are the tracked download states the Radarr and Sonarr queues
// show for each state of a job.
var wireStates = map[domain.TrackedDownloadState]string{
	domain.TrackedDownloadStateQueued: "downloading", domain.TrackedDownloadStateDownloading: "downloading",
	domain.TrackedDownloadStateImportPending: "importPending", domain.TrackedDownloadStateImporting: "importing",
	domain.TrackedDownloadStateImported: "imported", domain.TrackedDownloadStateImportBlocked: "importBlocked",
	domain.TrackedDownloadStateFailed: "failed",
}

// recordCommittedJobs keeps, before recovery, every job the queue shows in
// the restarted store: what the crashed process committed.
func recordCommittedJobs(ctx context.Context, w *World, st *store.Store, _ *Step) ([]Problem, error) {
	rows, err := st.ReaderDB().QueryContext(ctx, `SELECT download_id, media_type, state, removal, imported_at IS NOT NULL, episode_ids FROM download_jobs`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	jobs := []committedJob{}
	for rows.Next() {
		var j committedJob
		var state, removal, episodes string
		var imported bool
		if err := rows.Scan(&j.DownloadID, &j.MediaType, &state, &removal, &imported, &episodes); err != nil {
			return nil, err
		}
		wire, shown := domain.DownloadJobFacts{State: domain.DownloadJobState(state), Removal: domain.DownloadJobRemoval(removal), Imported: imported}.Wire()
		if !shown {
			continue
		}
		j.DownloadID, j.Wire = strings.ToUpper(j.DownloadID), wireStates[wire]
		if j.MediaType == string(domain.MediaTypeSeries) {
			if err := json.Unmarshal([]byte(episodes), &j.EpisodeIDs); err != nil {
				return nil, fmt.Errorf("episode IDs of job %s: %w", j.DownloadID, err)
			}
			if len(j.EpisodeIDs) > 0 {
				first := j.EpisodeIDs[0]
				j.EpisodeID = &first
			}
			slices.Sort(j.EpisodeIDs)
		}
		if len(j.EpisodeIDs) == 0 {
			j.EpisodeIDs = nil
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(jobs)
	if err != nil {
		return nil, err
	}
	return nil, os.WriteFile(filepath.Join(w.Dir, committedJobsFile), b, 0o600)
}

// queuedJobs reports, for a restart after a crash, whether the queue a
// service shows with its client unreachable lists exactly the downloads
// whose job the crashed process committed, as recordCommittedJobs read
// them before recovery: each under its media, in its state, a series' with
// its episodes, and with no progress.
func queuedJobs(w *World, q QueueSnapshot) ([]Problem, error) {
	b, err := os.ReadFile(filepath.Join(w.Dir, committedJobsFile))
	if err != nil {
		return nil, err
	}
	var jobs []committedJob
	if err := json.Unmarshal(b, &jobs); err != nil {
		return nil, err
	}
	episodes := map[string][]int64{}
	for _, e := range q.TVEpisodes {
		var ids []int64
		raw, _ := e["episodeIds"].([]any)
		for _, id := range raw {
			if f, ok := id.(float64); ok {
				ids = append(ids, int64(f))
			}
		}
		slices.Sort(ids)
		if len(ids) > 0 {
			episodes[fmt.Sprint(e["id"])] = ids
		}
	}
	queued := []committedJob{}
	for media, records := range map[string][]map[string]any{string(domain.MediaTypeMovie): q.Movies, string(domain.MediaTypeSeries): q.TV} {
		for _, r := range records {
			j := committedJob{DownloadID: strings.ToUpper(fmt.Sprint(r["downloadId"])), MediaType: media, Wire: fmt.Sprint(r["trackedDownloadState"])}
			if media == string(domain.MediaTypeSeries) {
				j.EpisodeIDs = episodes[fmt.Sprint(r["id"])]
			}
			if raw, present := r["episodeId"]; present {
				f, ok := raw.(float64)
				if !ok {
					return []Problem{{"queue after a crash", fmt.Sprintf("record %v names episode %v, not a number", r["downloadId"], raw)}}, nil
				}
				id := int64(f)
				j.EpisodeID = &id
			}
			queued = append(queued, j)
		}
	}
	order := func(a, b committedJob) int {
		return strings.Compare(a.MediaType+" "+a.DownloadID, b.MediaType+" "+b.DownloadID)
	}
	slices.SortFunc(jobs, order)
	slices.SortFunc(queued, order)
	if !reflect.DeepEqual(jobs, queued) {
		return []Problem{{"queue after a crash", fmt.Sprintf("the queue lists %+v, the committed jobs are %+v", queued, jobs)}}, nil
	}
	return progressFallbacks(q), nil
}

// sameQueueAfterRestart: after a run that completed, a service on the
// restarted store, whose client cannot be reached, shows the same queue as
// before the restart, with no progress (design §5). With the client back,
// one refresh shows the queue as it was before the restart, progress and
// all. After a crash, the unreachable client's queue lists the jobs the
// crashed process committed, with no progress.
func sameQueueAfterRestart(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
	w.Client.SetUnreachable(true)
	defer w.Client.SetUnreachable(false)
	svc, err := w.serviceOn(st, Scenario{}, NewCrasher(w.Dir, 0))
	if err != nil {
		return nil, err
	}
	defer svc.Stop()
	// A refresh that cannot reach the client changes nothing the queue
	// shows.
	svc.RefreshActiveDownloadsIfStale(ctx, 0)
	unreachable, err := w.LiveQueueSnapshot(ctx, st, svc)
	if err != nil {
		return nil, err
	}
	// A crash at the commit after the poll's has the whole queue the poll
	// served before it; one earlier has only the jobs it committed.
	postPoll := crashedAt != nil && crashedAt.Kind == StepCommit && strings.HasSuffix(crashedAt.Detail, "crashtest.pollAndSnapshotQueue")
	if crashedAt != nil && !postPoll {
		return queuedJobs(w, unreachable)
	}
	if problems := progressFallbacks(unreachable); len(problems) > 0 {
		return problems, nil
	}
	before, err := readQueue(w, queueBeforeFile)
	if err != nil {
		return nil, err
	}
	if postPoll {
		if problems, err := queuedJobs(w, unreachable); err != nil || len(problems) > 0 {
			return problems, err
		}
		after, err := w.QueueSnapshot(ctx, st, svc)
		if err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(before, after) {
			return []Problem{{"queue after a crash", fmt.Sprintf("before %v, after %v", before, after)}}, nil
		}
		// The client is not back for a crashed run.
		return nil, nil
	}
	liveBefore, err := readQueue(w, liveQueueBeforeFile)
	if err != nil {
		return nil, err
	}
	after, err := w.QueueSnapshot(ctx, st, svc)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(before, after) {
		return []Problem{{"queue after restart", fmt.Sprintf("before %v, after %v", before, after)}}, nil
	}

	w.Client.SetUnreachable(false)
	svc.RefreshActiveDownloadsIfStale(ctx, 0)
	back, err := w.LiveQueueSnapshot(ctx, st, svc)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(liveBefore, back) {
		return []Problem{{"queue with the client back", fmt.Sprintf("before %v, after %v", liveBefore, back)}}, nil
	}
	return nil, nil
}

// importedOrSwapped is reusedOnlyIfSwapped for TV: the client reused the id
// for content nothing grabbed, which is imported but cannot be proven a
// whole grabbed download, so it stays; without the reuse the grabbed
// download is imported and removed.
func importedOrSwapped(old, next release) verifyFunc {
	return func(ctx context.Context, w *World, st *store.Store, crashedAt *Step) ([]Problem, error) {
		if _, err := os.Stat(filepath.Join(w.Dir, swappedMarker)); err == nil {
			return all(imported(next), stillListed(next))(ctx, w, st, crashedAt)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return all(imported(old), removedFromClient(old))(ctx, w, st, crashedAt)
	}
}

// importedEpisodes is imported for some of r's videos: those whose names
// carry one of the episode tags.
func importedEpisodes(r release, tags ...string) verifyFunc {
	part := release{id: r.id, title: r.title, addedAt: r.addedAt, videos: map[string]string{}}
	for name, content := range r.videos {
		if slices.Contains(tags, episodeTag(name)) {
			part.videos[name] = content
		}
	}
	return imported(part)
}
