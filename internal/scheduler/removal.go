package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/jobs"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// removeAuthorised removes a job's item from its client and records it.
// A removal that fails leaves the job authorised; the next poll proves it
// again and retries. A read-only client's refusal is download.ErrReadOnly:
// no retry can remove the item, so the removal is dropped and the item
// stays, as a queue-only removal leaves it. A refusal that deleted
// nothing (download.RemovalRefused: the item is not ready, being written
// to, or a blackhole would reach the library) ends the authority with
// removal_refused: the job stays in the queue as it was left, imported or
// failed, with a message saying why, and nothing replays the removal. It
// must not stay authorised: an authorised removal whose item a poll stops
// listing is taken as done.
func (s *Service) removeAuthorised(ctx context.Context, client download.Client, job sqlc.DownloadJob, item download.DownloadItem, gen string, now time.Time) error {
	err := s.removeOutsideLibrary(ctx, client, item.DownloadID)
	if download.RemovalRefused(err) {
		refused, terr := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobRemovalRefused, "", now)
		if terr != nil {
			// The refusal could not be recorded: the job stays authorised,
			// and the failure goes to the caller as one, not as a refusal
			// it would keep quiet about. Nothing was removed.
			return download.NothingRemoved(fmt.Errorf("remove %q from its client: %v; record the refusal: %w", item.DownloadID, err, terr))
		}
		title := removalRefusedTitle
		if errors.Is(err, download.ErrWatchFolderInLibrary) {
			title = keptInLibraryTitle
		}
		if _, merr := s.setJobMessage(ctx, refused, title, []string{err.Error()}, now); merr != nil {
			return merr
		}
		return fmt.Errorf("remove %q from its client: %w", item.DownloadID, err)
	}
	if err != nil && !errors.Is(err, download.ErrNotFound) {
		if errors.Is(err, download.ErrReadOnly) {
			if _, terr := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobIgnore, "", now); terr != nil {
				return terr
			}
			s.progress.drop(job.ID)
		}
		return fmt.Errorf("remove %q from its client: %w", item.DownloadID, err)
	}
	if _, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobClientRemoved, gen, now); err != nil {
		return err
	}
	s.progress.drop(job.ID)
	return nil
}

// removeOutsideLibrary asks the client to remove an item with its data.
// A client that deletes its items' files itself, a blackhole, checks the
// item against the library and deletes the tree it checked in one
// operation (download.RemoveItemOutsideRoots), holding the store's
// writes: a root or catalogued file recorded meanwhile commits either
// before the check, which then refuses, or after the delete.
func (s *Service) removeOutsideLibrary(ctx context.Context, client download.Client, downloadID string) error {
	if !download.RemovesFilesItself(client.Config()) {
		return client.RemoveItem(ctx, downloadID, true)
	}
	return s.store.HoldWrites(ctx, func() error {
		roots, err := s.libraryPaths(ctx)
		if err != nil {
			return download.NothingRemoved(err)
		}
		return download.RemoveItemOutsideRoots(ctx, client, downloadID, roots)
	})
}

// keptByClient reports a removal refusal that keeps the item where it is,
// which a poll does not retry as a failure.
func keptByClient(err error) bool {
	return errors.Is(err, download.ErrReadOnly) || download.RemovalRefused(err)
}

// checkRemovalOutsideLibrary refuses, with download.ErrWatchFolderInLibrary,
// a removal from a client that deletes its own files where they could be
// library files: under a registered or configured root, one a catalogued
// movie or series still names, a catalogued movie's or series' own folder,
// or a folder a catalogued file is in.
func (s *Service) checkRemovalOutsideLibrary(ctx context.Context, cfg domain.DownloadClientConfig, downloadID string) error {
	if !download.RemovesFilesItself(cfg) {
		return nil
	}
	roots, err := s.libraryPaths(ctx)
	if err != nil {
		return err
	}
	return download.CheckRemovalOutsideRoots(cfg, downloadID, roots)
}

// libraryPaths are the paths a client deleting its own files must not
// reach: the registered and configured roots, the roots catalogued movies
// and series still name, their own folders, and the folders catalogued
// files are in.
func (s *Service) libraryPaths(ctx context.Context) ([]string, error) {
	roots, err := s.loadRootFolders(ctx)
	if err != nil {
		return nil, err
	}
	named, err := s.store.ReadQueries().ListCatalogRootFolderPaths(ctx)
	if err != nil {
		return nil, fmt.Errorf("list catalogued root folders: %w", err)
	}
	folders, err := s.store.ReadQueries().ListCatalogFileFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list catalogued file folders: %w", err)
	}
	media, err := s.store.ReadQueries().ListCatalogMediaFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list catalogued media folders: %w", err)
	}
	return slices.Concat(roots, named, folders, media), nil
}

// removesFilesItself reports whether the job's client deletes its items'
// files itself (download.RemovesFilesItself). A client that no longer
// exists deletes nothing.
func (s *Service) removesFilesItself(ctx context.Context, job sqlc.DownloadJob) (bool, error) {
	_, cfg, err := s.clientFor(ctx, job.ClientID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return download.RemovesFilesItself(cfg), nil
}

// keepIfInLibrary refuses, with download.ErrWatchFolderInLibrary, removing
// a job's item from a client that would delete it where library files
// could be, and tells the job why.
func (s *Service) keepIfInLibrary(ctx context.Context, job sqlc.DownloadJob, cfg domain.DownloadClientConfig, downloadID string, now time.Time) error {
	if err := s.checkRemovalOutsideLibrary(ctx, cfg, downloadID); err != nil {
		if !errors.Is(err, download.ErrWatchFolderInLibrary) {
			return err
		}
		if _, merr := s.setJobMessage(ctx, job, keptInLibraryTitle, []string{err.Error()}, now); merr != nil {
			return merr
		}
		return err
	}
	if hasMessage(job, keptInLibraryTitle) {
		// The library no longer holds the item back.
		if _, err := s.setJobMessage(ctx, job, keptInLibraryTitle, nil, now); err != nil {
			return err
		}
	}
	return nil
}

// removalRefusedTitle titles the message of a job whose removal ended
// refused, other than for the library (keptInLibraryTitle). The poll's own
// reasons for keeping a download, under keptInClientTitle, leave it as it
// is; the job's next removal, or its dismissal, ends it.
const removalRefusedTitle = "Removal refused"

// removalCutShort is the message of a job whose removal of an item of
// unknown generation was cut short and is not replayed.
const removalCutShort = "The removal of this download was cut short and is not retried by itself, because the download client gives no way to tell it from a later download with the same ID. Remove it again once it is no longer needed."

// keptInLibraryTitle titles the message of a job whose removal was refused
// because its client would delete it where library files could be. Only a
// later check of that removal that passes drops it: the poll's own reasons
// for keeping a download, under keptInClientTitle, leave it as it is.
const keptInLibraryTitle = "Download kept in library"

// removeFailedDownload removes a failed download nothing was imported
// from. One an import read, in any generation, is kept: its files may be
// all that is left of what the import did not finish.
func (s *Service) removeFailedDownload(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) error {
	gen := download.Generation(cfg.Kind, item)
	if job.Generation != "" {
		if err := s.failedRemovalStands(ctx, client, cfg, job); err != nil {
			_, err := s.setJobMessages(ctx, job, message(keptInClientTitle, err.Error()), now)
			return err
		}
	}
	next, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobFailedCleanup, gen, now)
	switch {
	case errors.Is(err, jobs.ErrImportedFrom):
		_, err := s.setJobMessages(ctx, job, message(keptInClientTitle, "an import of this download was started; remove it once its files are no longer needed"), now)
		return err
	case errors.Is(err, domain.ErrInvalidStateTransition):
		// Its generation is unknown: kept (I6).
		_, err := s.setJobMessages(ctx, job, message(keptInClientTitle, keptUnknownGeneration), now)
		return err
	case err != nil:
		return err
	}
	return s.removeFailedAuthorised(ctx, client, cfg, next, item, now)
}

// removeFailedAuthorised removes the item of a failed download whose
// cleanup is authorised, once the cleanup still stands.
func (s *Service) removeFailedAuthorised(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, item download.DownloadItem, now time.Time) error {
	if media, ok := jobMedia(job); ok {
		// An import of the media starting now would read the files.
		lock, err := fsjournal.LockMedia(ctx, s.store, media)
		if err != nil {
			return err
		}
		defer lock.Unlock()
	}
	if err := s.failedRemovalStands(ctx, client, cfg, job); err != nil {
		_, err := s.setJobMessages(ctx, job, message(keptInClientTitle, err.Error()), now)
		return err
	}
	if err := s.removeAuthorised(ctx, client, job, item, job.Generation, now); err != nil && !keptByClient(err) {
		return err
	}
	return nil
}

// failedRemovalStands checks, just before a failed download's cleanup is
// authorised or carried out, what the client would delete. A cleanup of
// the movie or series recorded before file operations named their job may
// still need the download's files. The client deletes by ID, so the ID
// must still name the failed item of the job's generation.
func (s *Service) failedRemovalStands(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, job sqlc.DownloadJob) error {
	if job.Generation == "" {
		return errors.New("the client named no generation for this download")
	}
	var pending bool
	var err error
	switch {
	case job.MovieID.Valid:
		pending, err = importer.MovieCleanupPending(ctx, s.store, job.MovieID.Int64)
	case job.SeriesID.Valid:
		pending, err = importer.SeriesCleanupPending(ctx, s.store, job.SeriesID.Int64)
	default:
		// A manual import may have read its files into any movie or
		// series, and nothing says which: its cleanup cannot be checked.
		return errors.New("the download names no movie or series, so whether an import still needs its files cannot be checked")
	}
	if err != nil {
		return err
	}
	if pending {
		return errors.New("file operations of this download's media are unfinished")
	}
	live, found, err := liveItemOf(ctx, client, cfg, job)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%q is no longer listed by the client", jobs.DetailsOf(job).ClientDownloadID)
	}
	if live.Status != download.ItemStatusFailed || download.Generation(cfg.Kind, live) != job.Generation {
		return fmt.Errorf("%q changed in the client before removal", strings.TrimSpace(live.DownloadID))
	}
	return nil
}

// liveItemOf lists the client again and returns the item a job's ID names
// now. The client removes by ID, so the ID must name exactly one item: as
// the client spells it for SABnzbd, whose IDs are case-sensitive, and
// regardless of case for the others.
func liveItemOf(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, job sqlc.DownloadJob) (download.DownloadItem, bool, error) {
	if cfg.Kind == domain.DownloadClientKindSABnzbd && strings.TrimSpace(job.ClientDownloadID) == "" {
		return download.DownloadItem{}, false, fmt.Errorf("the client's spelling of %q is not known yet", job.DownloadID)
	}
	items, err := client.GetItems(ctx)
	if err != nil {
		return download.DownloadItem{}, false, fmt.Errorf("recheck %q before removal: %w", job.DownloadID, err)
	}
	var match []download.DownloadItem
	for _, item := range items {
		if sameClientID(cfg.Kind, item.DownloadID, job) {
			match = append(match, item)
		}
	}
	switch len(match) {
	case 0:
		return download.DownloadItem{}, false, nil
	case 1:
		return match[0], true, nil
	}
	return download.DownloadItem{}, false, fmt.Errorf("the client lists %d items under %q", len(match), job.ClientDownloadID)
}

// sameClientID reports whether a listed ID names a job's item: exactly as
// the job recorded it for SABnzbd, regardless of case for the others.
func sameClientID(kind domain.DownloadClientKind, listed string, job sqlc.DownloadJob) bool {
	if kind == domain.DownloadClientKindSABnzbd {
		return strings.TrimSpace(listed) == strings.TrimSpace(job.ClientDownloadID)
	}
	return jobs.NormalizeDownloadID(listed) == job.DownloadID
}

// userRemoval is a user's removal of a job's item as the client lists it
// now: looked up and checked, nothing recorded yet. A removal with an end
// needs no client: its client or its item is gone.
type userRemoval struct {
	client download.Client
	item   download.DownloadItem
	gen    string
	end    domain.DownloadJobEvent
}

// planUserRemoval looks up what removing a job's item for the user takes:
// the request is the authority, whatever the job's generation. The item
// is the one the client lists now under the job's ID and generation; one
// it no longer lists, or that the listing finds as another job's or no
// job's yet, needs no removal. A
// blackhole watching the library is refused with
// download.ErrWatchFolderInLibrary once the client is listed, before
// anything of the request is recorded: the item and its job stay as they
// were, with a message saying why.
func (s *Service) planUserRemoval(ctx context.Context, job sqlc.DownloadJob, now time.Time) (userRemoval, error) {
	client, cfg, err := s.clientFor(ctx, job.ClientID)
	if errors.Is(err, sql.ErrNoRows) {
		return userRemoval{end: domain.DownloadJobIgnore}, nil
	}
	if err != nil {
		return userRemoval{}, err
	}
	item, found, err := liveItemOf(ctx, client, cfg, job)
	if err != nil {
		return userRemoval{}, fmt.Errorf("remove %q from %q: %w", job.DownloadID, cfg.Name, err)
	}
	gen := download.Generation(cfg.Kind, item)
	if found && job.Generation == "" {
		// A job of unknown generation matches whatever the client lists
		// under its ID only when the listing finds it: the item is another
		// job's when that job is what the listing finds, and no job's yet
		// when it finds none, as when a failed job is the newest under
		// the ID and the client has begun naming a generation.
		owner, err := jobs.Find(ctx, s.store.ReadQueries(), job.ClientID, job.DownloadID, gen)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return userRemoval{}, fmt.Errorf("remove %q from %q: %w", job.DownloadID, cfg.Name, err)
		}
		found = err == nil && owner.ID == job.ID
	}
	if !found || (job.Generation != "" && gen != job.Generation) {
		if domain.DownloadJobState(job.State) == domain.DownloadJobRemovalAuthorised && job.Removal == string(domain.DownloadJobRemovalUser) {
			return userRemoval{end: domain.DownloadJobIgnore}, nil
		}
		return userRemoval{end: domain.DownloadJobVanish}, nil
	}
	if err := s.keepIfInLibrary(ctx, job, cfg, item.DownloadID, now); err != nil {
		return userRemoval{}, err
	}
	// An item not ready to remove is refused before anything of the
	// request is recorded, a blocklist entry above all.
	if err := download.CheckRemovalReady(cfg, item.DownloadID); err != nil {
		return userRemoval{}, err
	}
	return userRemoval{client: client, item: item, gen: gen}, nil
}

// removeForUser records and carries out a user's removal planned by
// planUserRemoval. A removal already authorised is carried out again, as
// the user's: an earlier request whose delete failed, or one on an
// import's or a failed download's authority, which the request takes over.
func (s *Service) removeForUser(ctx context.Context, job sqlc.DownloadJob, r userRemoval, now time.Time) error {
	if r.end != "" {
		_, err := jobs.TransitionDurable(ctx, s.store, job.ID, r.end, "", now)
		return err
	}
	if domain.DownloadJobState(job.State) != domain.DownloadJobRemovalAuthorised || job.Removal != string(domain.DownloadJobRemovalUser) {
		// Recorded before the client is asked: a delete that fails is
		// retried as the user's, not on the authority it took over.
		var err error
		if job, err = jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobUserRemove, r.gen, now); err != nil {
			return err
		}
	}
	return s.removeUserAuthorised(ctx, r.client, job, r.item, r.gen, now)
}

// removeUserAuthorised carries out a user's authorised removal. A client
// that removes nothing (read-only) keeps the item: the request is dropped,
// and the job leaves the queue. A refusal that deleted nothing (an item
// not ready, a blackhole watching the library) is the caller's to report:
// the item and its job stay, and the user may ask again.
func (s *Service) removeUserAuthorised(ctx context.Context, client download.Client, job sqlc.DownloadJob, item download.DownloadItem, gen string, now time.Time) error {
	if err := s.removeAuthorised(ctx, client, job, item, gen, now); err != nil && !errors.Is(err, download.ErrReadOnly) {
		return err
	}
	return nil
}

// resumeUserRemoval carries out a user's removal that was cut short, for
// the generation the user's request saw, after listing the client again.
// One of unknown generation cannot be told from a later item under its ID:
// it is never replayed. It ends as refused, the job in the queue as it was
// left, so the user can ask again for what is listed now, the rest of an
// item a failed delete left among it.
func (s *Service) resumeUserRemoval(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, job sqlc.DownloadJob, now time.Time) error {
	if job.Generation == "" {
		refused, err := jobs.TransitionDurable(ctx, s.store, job.ID, domain.DownloadJobRemovalRefused, "", now)
		if err != nil {
			return err
		}
		_, err = s.setJobMessage(ctx, refused, removalRefusedTitle, []string{removalCutShort}, now)
		return err
	}
	item, found, err := liveItemOf(ctx, client, cfg, job)
	if err != nil {
		return err
	}
	if !found || download.Generation(cfg.Kind, item) != job.Generation {
		// Its item is gone; the listing that misses it ends the job.
		return nil
	}
	// A poll carrying out the removal keeps an item it may not remove, as
	// the message on the job says.
	if err := s.removeUserAuthorised(ctx, client, job, item, job.Generation, now); err != nil && !download.RemovalRefused(err) {
		return err
	}
	return nil
}

// clientFor builds the client of a configured download client.
func (s *Service) clientFor(ctx context.Context, clientID int64) (download.Client, domain.DownloadClientConfig, error) {
	row, err := s.store.ReadQueries().GetDownloadClient(ctx, clientID)
	if err != nil {
		return nil, domain.DownloadClientConfig{}, err
	}
	entry, err := downloadClientEntryFromSQLC(row)
	if err != nil {
		return nil, domain.DownloadClientConfig{}, err
	}
	client, err := s.buildDownloadClient(entry)
	if err != nil {
		return nil, entry.cfg, fmt.Errorf("build download client %q: %w", entry.cfg.Name, err)
	}
	return client, entry.cfg, nil
}

// sameListedID reports whether two listed IDs name one item: exactly for
// SABnzbd, whose IDs are case-sensitive, regardless of case for the others.
func sameListedID(kind domain.DownloadClientKind, a, b string) bool {
	if kind == domain.DownloadClientKindSABnzbd {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// errNotTheProvenItem is a recheck that found the proven item gone, or
// another item under its ID: the client is told nothing of the import.
var errNotTheProvenItem = errors.New("the client no longer lists the imported item")

// sameLiveItem lists the client again and checks it still reports the item
// that was proven, unchanged: a re-added item reuses the ID. An item gone
// or replaced is errNotTheProvenItem too; one that only stopped being
// removable is still the imported item.
func sameLiveItem(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, proven download.DownloadItem) error {
	live, err := sameListedItem(ctx, client, cfg, proven)
	if err != nil {
		return err
	}
	if live.Status != download.ItemStatusCompleted || !live.CanBeRemoved {
		return fmt.Errorf("%w: %q changed in the client before removal", importer.ErrEpisodeDownloadUnproven, proven.DownloadID)
	}
	return nil
}

// sameListedItem lists the client again and returns the item under the
// proven one's ID, failing with errNotTheProvenItem when it is gone or
// another item: its title, path or generation changed.
func sameListedItem(ctx context.Context, client download.Client, cfg domain.DownloadClientConfig, proven download.DownloadItem) (download.DownloadItem, error) {
	items, err := client.GetItems(ctx)
	if err != nil {
		return download.DownloadItem{}, fmt.Errorf("recheck %q before removal: %w", proven.DownloadID, err)
	}
	for _, live := range items {
		if !sameListedID(cfg.Kind, live.DownloadID, proven.DownloadID) {
			continue
		}
		if live.Title != proven.Title || live.OutputPath != proven.OutputPath ||
			download.Generation(cfg.Kind, live) != download.Generation(cfg.Kind, proven) {
			return download.DownloadItem{}, fmt.Errorf("%w: %w: %q changed in the client before removal", importer.ErrEpisodeDownloadUnproven, errNotTheProvenItem, proven.DownloadID)
		}
		return live, nil
	}
	return download.DownloadItem{}, fmt.Errorf("%w: %w: %q is no longer listed by the client", importer.ErrEpisodeDownloadUnproven, errNotTheProvenItem, proven.DownloadID)
}
