package invariants

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// CheckRemovals reports I3 for removals with no proof of a complete import of
// the same client generation, and I6 for removals of an unknown generation.
// A removal is authorised when its download job is in removal_authorised for
// the generation removed: on a proven import, on the user's request (any
// generation), or as the cleanup of a failed download. For an import the
// proof is also checked against live state: the movie's file must be in the
// catalog and on disk, and no cleanup for the download, legacy or in the
// journal, may be pending. Call
// it at the moment of removal; later upgrades, deletions or a reused download
// id legitimately change that state without retracting a removal that was
// proven.
func CheckRemovals(ctx context.Context, db *sql.DB, removals []ClientRemoval) ([]Violation, error) {
	var out []Violation
	for _, r := range removals {
		id := strings.ToUpper(strings.TrimSpace(r.DownloadID))
		subject := fmt.Sprintf("client %d download %s", r.ClientID, id)
		authorised, err := jobRemovalAuthorised(ctx, db, r.ClientID, id, r.Generation)
		if err != nil {
			return nil, err
		}
		if authorised {
			continue
		}
		if r.Generation == "" {
			out = append(out, Violation{I6AmbiguityKeeps, subject, "removed from the client although its generation is unknown"})
			continue
		}
		out = append(out, Violation{I3RemovalProof, subject, "removed from the client without a complete import of generation " + r.Generation})
	}
	sortViolations(out)
	return out, nil
}

// sameGeneration compares generations as the times they name, so a record
// written with another RFC 3339 precision still matches.
func sameGeneration(recorded, gen string) bool {
	a, errA := time.Parse(time.RFC3339Nano, recorded)
	b, errB := time.Parse(time.RFC3339Nano, gen)
	return errA == nil && errB == nil && a.Equal(b)
}

// jobRemovalAuthorised: a download job of the client and ID is authorised
// for removal. With the user's authority any generation is theirs to remove;
// a failed download's cleanup needs the generation removed; an import's
// authorisation needs it too, and a catalogued movie file on disk with no
// cleanup pending for the download.
func jobRemovalAuthorised(ctx context.Context, db *sql.DB, clientID int64, downloadID, gen string) (bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, generation, removal, media_type, coalesce(movie_id, 0), coalesce(series_id, 0), plan_json
FROM download_jobs WHERE client_id = ? AND download_id = ? AND state = 'removal_authorised'`, clientID, downloadID)
	if err != nil {
		return false, fmt.Errorf("list authorised removals for %s: %w", downloadID, err)
	}
	type authorised struct {
		id                                   int64
		generation, removal, mediaType, plan string
		movieID, seriesID                    int64
	}
	var found []authorised
	for rows.Next() {
		var a authorised
		if err := rows.Scan(&a.id, &a.generation, &a.removal, &a.mediaType, &a.movieID, &a.seriesID, &a.plan); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan authorised removal: %w", err)
		}
		found = append(found, a)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	for _, a := range found {
		switch {
		case a.removal == "user" && (a.generation == "" || sameGeneration(a.generation, gen)):
			return true, nil
		case a.generation == "" || !sameGeneration(a.generation, gen):
			continue
		case a.removal == "failed":
			return true, nil
		case a.removal == "import" && a.mediaType == "movie" && a.movieID > 0:
			files, err := liveCatalogFiles(ctx, db, "movie_files", `SELECT id FROM movie_files WHERE movie_id = ?`, a.movieID)
			if err != nil || files == 0 {
				return false, err
			}
			if pending, err := journalCleanupPending(ctx, db, fsjournal.Movie(a.movieID)); err != nil || pending {
				return false, err
			}
			pending, err := cleanupPendingFor(ctx, db, fmt.Sprintf("importer:pending_cleanup:movie:%d", a.movieID), downloadID)
			return !pending, err
		case a.removal == "import" && a.mediaType == "series" && a.seriesID > 0:
			ok, installed, err := episodeJobFullyImported(ctx, db, a.id, a.plan)
			if err != nil || !ok {
				return false, err
			}
			if open, err := fsjournal.HasOpenOps(ctx, sqlc.New(db), fsjournal.Series(a.seriesID)); err != nil || open {
				return false, err
			}
			if kept, err := refusedLeftInDownload(ctx, db, a.seriesID, a.plan, installed); err != nil || kept {
				return false, err
			}
			pending, err := cleanupPendingFor(ctx, db, fmt.Sprintf("importer:pending_cleanup:series:%d", a.seriesID), downloadID)
			return !pending, err
		}
	}
	return false, nil
}

// episodeJobFullyImported: every episode the job's plan targets has a video
// the job placed (or an import recorded before jobs) whose episode file is
// catalogued, on disk and linked to every episode the plan names for it,
// and so does every video the plan meant to import, unless it matched no
// episode: a removal deletes those videos too. As ProveEpisodeDownload,
// every receipt and latest placement must still stand, and a video the
// library already held covers no episode. installed are the library files
// so proven.
func episodeJobFullyImported(ctx context.Context, db *sql.DB, jobID int64, planJSON string) (_ bool, installed []string, _ error) {
	var plan struct {
		EpisodeIDs []int64            `json:"episodeIds"`
		Videos     map[string][]int64 `json:"videos"`
		Receipts   map[string]struct {
			EpisodeFileID int64           `json:"episodeFileId"`
			EpisodeIDs    []int64         `json:"episodeIds"`
			Destination   string          `json:"destination"`
			Identity      json.RawMessage `json:"identity"`
		} `json:"receipts"`
		Present   map[string]int64 `json:"present"`
		Unmatched []string         `json:"unmatched"`
	}
	if err := json.Unmarshal([]byte(planJSON), &plan); err != nil {
		return false, nil, nil //nolint:nilerr // an undecodable plan is not proof, not a checker failure
	}
	if len(plan.EpisodeIDs) == 0 {
		return false, nil, nil
	}
	catalog, err := loadCatalog(ctx, db)
	if err != nil {
		return false, nil, err
	}
	fileAt := make(map[string]int64)
	for _, f := range catalog {
		if f.table == "episode_files" && len(checkCatalog([]catalogFile{f})) == 0 {
			fileAt[f.path] = f.id
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT src, dst, dst_identity FROM file_ops WHERE job_id = ? AND kind = 'place' AND status IN ('applied', 'done') ORDER BY id`, jobID)
	if err != nil {
		return false, nil, fmt.Errorf("list placements of job %d: %w", jobID, err)
	}
	type placement struct{ src, dst, identity string }
	var placements []placement
	for rows.Next() {
		var p placement
		if err := rows.Scan(&p.src, &p.dst, &p.identity); err != nil {
			_ = rows.Close()
			return false, nil, err
		}
		placements = append(placements, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, nil, err
	}
	// A retry places a source again: only its latest placement is what the
	// import left, as ProveEpisodeDownload reads it, and a receipt for a
	// source the job placed proves nothing.
	latest := make(map[string]int, len(placements))
	for i, p := range placements {
		latest[filepath.Clean(p.src)] = i
	}
	live := make(map[int64]bool, len(fileAt))
	pathOf := make(map[int64]string, len(fileAt))
	for p, id := range fileAt {
		live[id] = true
		pathOf[id] = p
	}
	// linked reports whether the episode file is catalogued and every
	// episode names it.
	linked := func(fileID int64, episodes []int64) (bool, error) {
		if !live[fileID] {
			return false, nil
		}
		for _, episodeID := range episodes {
			var ok bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM episodes WHERE id = ? AND episode_file_id = ?)`, episodeID, fileID).Scan(&ok); err != nil {
				return false, fmt.Errorf("check episode %d link: %w", episodeID, err)
			}
			if !ok {
				return false, nil
			}
		}
		return true, nil
	}
	covered := make(map[int64]bool)
	stands := make(map[string]bool)
	// prove counts a video the job installed, a receipt or its latest
	// placement: as ProveEpisodeDownload verifies each, one that no longer
	// stands, catalogued at its destination and linked, fails the whole
	// proof. The catalog is checked first, as the importer does: a file
	// it no longer binds proves nothing, whatever is on disk. A receipt
	// stands only by its full content digest; a placement may stand by
	// the journal's stat identity.
	prove := func(src, dst, identity string, fileID int64, episodes []int64, receipt bool) (bool, error) {
		if pathOf[fileID] != dst {
			return false, nil
		}
		if ok, err := linked(fileID, episodes); err != nil || !ok {
			return false, err
		}
		if receipt && !hasContentDigest(identity) {
			return false, nil
		}
		if ok, err := placementStands(ctx, dst, identity); err != nil || !ok {
			return false, err
		}
		stands[src] = true
		for _, id := range episodes {
			covered[id] = true
		}
		installed = append(installed, dst)
		return true, nil
	}
	for src, r := range plan.Receipts {
		if _, placed := latest[filepath.Clean(src)]; placed {
			continue
		}
		if ok, err := prove(filepath.Clean(src), filepath.Clean(r.Destination), string(r.Identity), r.EpisodeFileID, r.EpisodeIDs, true); err != nil || !ok {
			return false, nil, err
		}
	}
	for i, p := range placements {
		if latest[filepath.Clean(p.src)] != i {
			continue
		}
		eps, ok := plan.Videos[filepath.Clean(p.src)]
		if !ok {
			continue
		}
		// The path may hold another file since, catalogued in its place.
		dst := filepath.Clean(p.dst)
		if ok, err := prove(filepath.Clean(p.src), dst, p.identity, fileAt[dst], eps, false); err != nil || !ok {
			return false, nil, err
		}
	}
	// A video the library already held counts for the import, not as proof
	// of it: it covers no episode.
	for src, fileID := range plan.Present {
		eps := plan.Videos[filepath.Clean(src)]
		if len(eps) == 0 {
			continue
		}
		if ok, err := linked(fileID, eps); err != nil {
			return false, nil, err
		} else if ok {
			stands[filepath.Clean(src)] = true
		}
	}
	for _, id := range plan.EpisodeIDs {
		if !covered[id] {
			return false, nil, nil
		}
	}
	for src := range plan.Videos {
		if !stands[filepath.Clean(src)] && !slices.Contains(plan.Unmatched, filepath.Clean(src)) {
			return false, nil, nil
		}
	}
	return true, installed, nil
}

// journalCleanupPending is the journal's part of the movie cleanup an
// import's removal waits for (importer.MovieCleanupPending): a file
// operation of the movie is unfinished, or a source removal recovery
// refused left its file in the download or its hold.
func journalCleanupPending(ctx context.Context, db *sql.DB, media fsjournal.Media) (bool, error) {
	q := sqlc.New(db)
	if open, err := fsjournal.HasOpenOps(ctx, q, media); err != nil || open {
		return open, err
	}
	refused, err := fsjournal.RefusedSourceRemovals(ctx, q, media)
	if err != nil {
		return false, fmt.Errorf("list refused source removals of %s: %w", media, err)
	}
	for _, r := range refused {
		if (r.Src != "" && exists(r.Src)) || (r.Hold != "" && exists(r.Hold)) {
			return true, nil
		}
	}
	return false, nil
}

// refusedLeftInDownload reports whether a source removal recovery refused
// for the series left a file inside the job's download, as
// ProveEpisodeDownload's keptInDownload refuses it: a hold always counts,
// and a refused source counts until it is proven to be what an import
// took, a hard link of a library file the import is proven to have
// installed (installed, as episodeJobFullyImported verified them) or the
// source of a committed placement that still holds the placed content.
// Removing the download deletes it.
func refusedLeftInDownload(ctx context.Context, db *sql.DB, seriesID int64, planJSON string, installed []string) (bool, error) {
	var plan struct {
		SourceRoot string `json:"sourceRoot"`
	}
	if err := json.Unmarshal([]byte(planJSON), &plan); err != nil || plan.SourceRoot == "" {
		return false, nil //nolint:nilerr // no recorded download root: episodeJobFullyImported decides
	}
	root := filepath.Clean(plan.SourceRoot)
	q := sqlc.New(db)
	refused, err := fsjournal.RefusedSourceRemovals(ctx, q, fsjournal.Series(seriesID))
	if err != nil {
		return false, fmt.Errorf("list refused source removals of series %d: %w", seriesID, err)
	}
	var placed []fsjournal.ImportedSource
	for _, r := range refused {
		for _, p := range []string{r.Hold, r.Src} {
			if p == "" {
				continue
			}
			p = filepath.Clean(p)
			if rel, err := filepath.Rel(root, p); err != nil || !filepath.IsLocal(rel) {
				continue
			}
			info, err := os.Lstat(p)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return true, nil //nolint:nilerr // a file the checker cannot read counts as kept, as exists does
			}
			if p != filepath.Clean(r.Src) {
				return true, nil
			}
			if placed == nil {
				if placed, err = fsjournal.ImportedSources(ctx, q, fsjournal.Series(seriesID)); err != nil {
					return false, fmt.Errorf("list committed imports of series %d: %w", seriesID, err)
				}
			}
			if taken, err := takenByImport(ctx, p, info, placed, installed); err != nil || !taken {
				return !taken, err
			}
		}
	}
	return false, nil
}

// takenByImport reports whether the download file at path is proven to be
// what an import took.
func takenByImport(ctx context.Context, path string, info fs.FileInfo, placed []fsjournal.ImportedSource, installed []string) (bool, error) {
	for _, dest := range installed {
		if dinfo, err := os.Lstat(dest); err == nil && dinfo.Mode().IsRegular() && os.SameFile(info, dinfo) {
			return true, nil
		}
	}
	for _, p := range placed {
		if filepath.Clean(p.Src) != path || !p.SrcID.Describes(info) {
			continue
		}
		if p.DstID.SysID != "" && p.DstID.SysID == p.SrcID.SysID {
			return true, nil
		}
		if ok, err := p.DstID.HoldsContent(ctx, path, info); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// hasContentDigest reports whether a recorded identity carries a content
// digest.
func hasContentDigest(recorded string) bool {
	var id fsjournal.Identity
	return json.Unmarshal([]byte(recorded), &id) == nil && id.ContentHash != ""
}

// placementStands reports whether the file at dst is still the one a
// placement recorded: by inode, size and mtime for a link, and by digest
// too when one was recorded, as ProveEpisodeDownload checks it. A
// placement with no recorded identity proves nothing.
func placementStands(ctx context.Context, dst, recorded string) (bool, error) {
	var id fsjournal.Identity
	if err := json.Unmarshal([]byte(recorded), &id); err != nil || id == (fsjournal.Identity{}) {
		return false, nil //nolint:nilerr // an unreadable identity is not proof, not a checker failure
	}
	if id.ContentHash != "" {
		ok, err := importer.MatchesRecordedIdentity(ctx, dst, json.RawMessage(recorded))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return ok, err
	}
	info, err := os.Lstat(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return id.Describes(info), nil
}

// liveCatalogFiles counts the catalog rows of table selected by query (which
// returns ids) whose file is on disk as a regular file with the recorded size.
func liveCatalogFiles(ctx context.Context, db *sql.DB, table, query string, arg int64) (int, error) {
	ids := make(map[int64]struct{})
	rows, err := db.QueryContext(ctx, query, arg)
	if err != nil {
		return 0, fmt.Errorf("select %s: %w", table, err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids[id] = struct{}{}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(ids) == 0 {
		return 0, err
	}
	catalog, err := loadCatalog(ctx, db)
	if err != nil {
		return 0, err
	}
	live := 0
	for _, f := range catalog {
		if _, ok := ids[f.id]; ok && f.table == table && len(checkCatalog([]catalogFile{f})) == 0 {
			live++
		}
	}
	return live, nil
}

// cleanupPendingFor reports whether the pending cleanup stored under key has
// an action for downloadID.
func cleanupPendingFor(ctx context.Context, db *sql.DB, key, downloadID string) (bool, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value_json FROM settings WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read pending cleanup %s: %w", key, err)
	}
	var actions []struct {
		DownloadID string `json:"downloadId"`
	}
	// Undecodable cleanup state counts as pending: it may name the download.
	if decoded := json.Unmarshal([]byte(raw), &actions) == nil; !decoded {
		return true, nil
	}
	for _, a := range actions {
		if strings.EqualFold(strings.TrimSpace(a.DownloadID), downloadID) {
			return true, nil
		}
	}
	return false, nil
}
