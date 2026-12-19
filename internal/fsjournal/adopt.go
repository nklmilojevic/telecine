package fsjournal

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// LegacyOp is one removal that cleanup code from before the journal
// recorded as committed and may not have finished.
type LegacyOp struct {
	// Kind is KindRetire, KindRemoveSource, KindRemove or KindRemoveDir.
	Kind Kind
	Src  string
	// Dst is the keeper for KindRetire and KindRemoveSource. KindRemove
	// leaves it empty. KindRemoveDir also leaves it empty unless Refuse is set
	// and the legacy move records the folder named by the catalog.
	Dst string
	// Hold is where that code parked the file before removing it. Empty
	// picks the journal's own hold.
	Hold      string
	RecycleTo string
	// RecycleID, when set, is the copy that code already left at RecycleTo,
	// which recovery accepts as the recycled file.
	RecycleID Identity
	SrcID     Identity
	DstID     Identity
	// Refuse, when set, records the op as aborted for this reason: its file
	// is kept and reported.
	Refuse string
}

// Adopt records ops as one committed group of media, in the same durable
// transaction as forget, which deletes the legacy record they came from, so
// adopting is done exactly once. The next recovery finishes the group. roots
// are recorded with the group as the directories it may change, in addition
// to the journal's own; every path must be under one of them. Refused ops
// are recorded as aborted and reported as problems.
func (j *Journal) Adopt(ctx context.Context, media Media, roots []string, ops []LegacyOp, forget func(q *sqlc.Queries) error) (Report, error) {
	if err := media.validate(); err != nil {
		return Report{}, err
	}
	jr, err := j.including(roots)
	if err != nil {
		return Report{}, err
	}
	var report Report
	group := newGroupID()
	var used []string
	for _, lo := range ops {
		if lo.Refuse != "" {
			// A refused op is never acted on.
			continue
		}
		if !lo.Kind.held() && lo.Kind != KindRemoveDir {
			return Report{}, fmt.Errorf("cannot adopt a %s op", lo.Kind)
		}
		for _, p := range []string{lo.Src, lo.Dst, lo.Hold, lo.RecycleTo} {
			if p == "" {
				continue
			}
			if !filepath.IsAbs(p) {
				return Report{}, fmt.Errorf("%s op path %q is not absolute", lo.Kind, p)
			}
			base, err := jr.rootOf(p)
			if err != nil {
				return Report{}, err
			}
			if !slices.Contains(used, base) {
				used = append(used, base)
			}
		}
	}
	rawRoots, err := jr.encodeRoots(used)
	if err != nil {
		return Report{}, err
	}
	now := j.now()
	err = j.withTx(ctx, func(q *sqlc.Queries) error {
		var refused []int64
		var copies []sqlc.SetFileOpRecycleIdentityParams
		for i, lo := range ops {
			seq := int64(i + 1)
			hold := lo.Hold
			if hold == "" && lo.Kind.held() {
				hold = holdPathFor(group, seq, lo.Src)
			}
			row, err := q.InsertFileOp(ctx, sqlc.InsertFileOpParams{
				GroupID:     group,
				Seq:         seq,
				MediaType:   string(media.Type),
				MediaID:     media.ID,
				Kind:        string(lo.Kind),
				Src:         filepath.Clean(lo.Src),
				Dst:         cleanOrEmpty(lo.Dst),
				HoldPath:    cleanOrEmpty(hold),
				RecycleTo:   cleanOrEmpty(lo.RecycleTo),
				Roots:       rawRoots,
				SrcIdentity: lo.SrcID.encode(),
				DstIdentity: lo.DstID.encode(),
				CreatedAt:   now,
			})
			if err != nil {
				return fmt.Errorf("record adopted %s op: %w", lo.Kind, err)
			}
			if !lo.RecycleID.isZero() && lo.Refuse == "" {
				copies = append(copies, sqlc.SetFileOpRecycleIdentityParams{RecycleIdentity: lo.RecycleID.encode(), ID: row.ID})
			}
			if lo.Refuse != "" {
				refused = append(refused, row.ID)
				report.Problems = append(report.Problems, Problem{GroupID: group, Seq: seq, Kind: lo.Kind, Path: lo.Src, Reason: lo.Refuse})
			}
		}
		if len(ops) > 0 {
			if _, err := q.CommitFileOpGroup(ctx, group); err != nil {
				return err
			}
		}
		for _, c := range copies {
			if n, err := q.SetFileOpRecycleIdentity(ctx, c); err != nil || n != 1 {
				return errors.Join(fmt.Errorf("record adopted recycle copy of op %d", c.ID), err)
			}
		}
		finished := sql.NullString{String: now, Valid: true}
		for _, id := range refused {
			if _, err := q.AbortFileOp(ctx, sqlc.AbortFileOpParams{FinishedAt: finished, ID: id}); err != nil {
				return err
			}
		}
		if forget != nil {
			return forget(q)
		}
		return nil
	})
	if err != nil {
		return Report{}, err
	}
	return report, nil
}

func cleanOrEmpty(p string) string {
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

// HasOpenOps reports whether media has a group that has not finished: one
// that will be rolled back, or one whose removals are still to run.
func HasOpenOps(ctx context.Context, q *sqlc.Queries, media Media) (bool, error) {
	n, err := q.CountOpenFileOpsForMedia(ctx, sqlc.CountOpenFileOpsForMediaParams{MediaType: string(media.Type), MediaID: media.ID})
	return n > 0, err
}

// RefusedRemoval is a source a committed or adopted group of media was to
// remove, which recovery kept because the file there was not proven to be
// the one the group placed.
type RefusedRemoval struct {
	Src  string
	Hold string
}

// RefusedSourceRemovals lists the source removals of media that recovery
// refused, oldest first.
func RefusedSourceRemovals(ctx context.Context, q *sqlc.Queries, media Media) ([]RefusedRemoval, error) {
	rows, err := q.ListRefusedSourceRemovalsForMedia(ctx, sqlc.ListRefusedSourceRemovalsForMediaParams{MediaType: string(media.Type), MediaID: media.ID})
	if err != nil {
		return nil, err
	}
	out := make([]RefusedRemoval, 0, len(rows))
	for _, row := range rows {
		out = append(out, RefusedRemoval{Src: row.Src, Hold: row.HoldPath})
	}
	return out, nil
}

// ImportedSource is a file a committed group of media placed.
type ImportedSource struct {
	Src   string
	Dst   string
	SrcID Identity
	// DstID is the placed file as the group committed it.
	DstID Identity
	// Removed is set when the same group removed the source after placing
	// it, as a move does.
	Removed bool
	// Successors are the keepers that later committed groups retired the
	// placed file in favour of, oldest first: an upgrade's new file, then
	// the file that replaced that one, and so on.
	Successors []Identity
	// Left are the files the group recorded as left where they were.
	Left []LeftFile
}

// LeftFile is a file a group left where it was, as it was at Intend.
type LeftFile struct {
	Path string
	ID   Identity
}

// ImportedSources lists the sources committed groups of media placed, oldest
// first.
func ImportedSources(ctx context.Context, q *sqlc.Queries, media Media) ([]ImportedSource, error) {
	return committedSources(ctx, q, media, false)
}

// RemovedSources lists the finished source removals of committed groups of
// media that placed nothing, oldest first: those startup adopted from
// cleanup recorded before the journal, and moves that adopted a hard link
// staged by hand. Each names the download file, the catalogued keeper it
// was verified against, the keepers later groups retired that one in
// favour of, and the files its group recorded leaving.
func RemovedSources(ctx context.Context, q *sqlc.Queries, media Media) ([]ImportedSource, error) {
	return committedSources(ctx, q, media, true)
}

// committedSources lists the placements of committed groups of media, or
// with removals set the source removals of groups that placed nothing,
// each followed through the retirements that finished after it.
func committedSources(ctx context.Context, q *sqlc.Queries, media Media, removals bool) ([]ImportedSource, error) {
	rows, err := q.ListCommittedFileOpsForMedia(ctx, sqlc.ListCommittedFileOpsForMediaParams{MediaType: string(media.Type), MediaID: media.ID})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b sqlc.FileOp) int { return cmp.Compare(a.ID, b.ID) })
	// The files each group left: read for the whole media when listing
	// placements, and per group for removals, whose groups placed nothing.
	left := make(map[string][]LeftFile)
	if !removals {
		leftovers, err := q.ListFileOpLeftoversForMedia(ctx, sqlc.ListFileOpLeftoversForMediaParams{MediaType: string(media.Type), MediaID: media.ID})
		if err != nil {
			return nil, fmt.Errorf("list files the groups of %s left: %w", media, err)
		}
		for _, l := range leftovers {
			id, err := decodeIdentity(l.Identity)
			if err != nil {
				return nil, errors.Join(fmt.Errorf("file %q group %s left", l.Path, l.GroupID), err)
			}
			left[l.GroupID] = append(left[l.GroupID], LeftFile{Path: l.Path, ID: id})
		}
	}
	leftOf := func(group string) ([]LeftFile, error) {
		if files, ok := left[group]; ok || !removals {
			return files, nil
		}
		rows, err := q.ListFileOpLeftovers(ctx, group)
		if err != nil {
			return nil, fmt.Errorf("list files group %s left: %w", group, err)
		}
		files := []LeftFile{}
		for _, l := range rows {
			id, err := decodeIdentity(l.Identity)
			if err != nil {
				return nil, errors.Join(fmt.Errorf("file %q group %s left", l.Path, group), err)
			}
			files = append(files, LeftFile{Path: filepath.Clean(l.Path), ID: id})
		}
		left[group] = files
		return files, nil
	}
	removed := make(map[[2]string]bool)
	placing := make(map[string]bool)
	// retirements indexes each finished retire by the stat of the file it
	// retired, in journal order.
	type retirement struct {
		at     int
		group  string
		keeper Identity
	}
	retirements := make(map[statKey][]retirement)
	for i, row := range rows {
		if Kind(row.Kind) == KindPlace {
			placing[row.GroupID] = true
		}
		if row.Status != string(statusDone) {
			continue
		}
		switch Kind(row.Kind) {
		case KindRemoveSource:
			removed[[2]string{row.GroupID, row.Src}] = true
		case KindRetire:
			retired, err := decodeIdentity(row.SrcIdentity)
			if err != nil {
				return nil, errors.Join(fmt.Errorf("op %d", row.ID), err)
			}
			if retired.SysID == "" {
				continue
			}
			keeper, err := decodeIdentity(row.DstIdentity)
			if err != nil {
				return nil, errors.Join(fmt.Errorf("op %d", row.ID), err)
			}
			k := retired.statKey()
			retirements[k] = append(retirements[k], retirement{at: i, group: row.GroupID, keeper: keeper})
		}
	}
	var out []ImportedSource
	for i, row := range rows {
		if removals {
			if Kind(row.Kind) != KindRemoveSource || row.Status != string(statusDone) || placing[row.GroupID] {
				continue
			}
		} else if Kind(row.Kind) != KindPlace {
			continue
		}
		srcID, err := decodeIdentity(row.SrcIdentity)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("op %d", row.ID), err)
		}
		dstID, err := decodeIdentity(row.DstIdentity)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("op %d", row.ID), err)
		}
		src := ImportedSource{Src: row.Src, Dst: row.Dst, SrcID: srcID, DstID: dstID, Removed: removed[[2]string{row.GroupID, row.Src}]}
		files, err := leftOf(row.GroupID)
		if err != nil {
			return nil, err
		}
		src.Left = slices.Clone(files)
		if removals {
			src.Src = filepath.Clean(src.Src)
		}
		// Follow the kept file through every later retire that finished,
		// by identity: a rename in between keeps the inode, size and mtime
		// but not the path, and another file may have taken the path since.
		cur, group, at := dstID, row.GroupID, i
		for cur.SysID != "" {
			// A bucket is in journal order: seek past the rows at or before
			// the cursor, then past the rest of the cursor's own group.
			bucket := retirements[cur.statKey()]
			next := sort.Search(len(bucket), func(k int) bool { return bucket[k].at > at })
			for next < len(bucket) && bucket[next].group == group {
				next++
			}
			if next == len(bucket) {
				break
			}
			r := bucket[next]
			src.Successors = append(src.Successors, r.keeper)
			cur, group, at = r.keeper, r.group, r.at
		}
		out = append(out, src)
	}
	return out, nil
}

// HoldsContent reports whether the regular file at path, described by
// info, holds the content id recorded, by reading it in full. An identity
// without a digest holds nothing provable.
func (id Identity) HoldsContent(ctx context.Context, path string, info fs.FileInfo) (bool, error) {
	if id.ContentHash == "" {
		return false, nil
	}
	roots, err := resolveRoots([]string{filepath.Dir(path)})
	if err != nil {
		return false, err
	}
	return id.sameContent(ctx, &rootedFS{fs: OS{}, roots: roots}, path, info)
}

// statKey is the inode, size and mtime of an identity, ignoring its digest.
type statKey struct {
	sysID string
	size  int64
	mtime int64
}

func (id Identity) statKey() statKey {
	return statKey{sysID: id.SysID, size: id.Size, mtime: id.ModTimeUnix}
}

// JobPlace is a placement a committed group of a download job made.
type JobPlace struct {
	Src, Dst     string
	SrcID, DstID Identity
}

// JobPlaces lists the placements committed groups of download job jobID
// made, oldest first: what the job imported. Called inside a group's commit,
// it includes that group.
func JobPlaces(ctx context.Context, q *sqlc.Queries, jobID int64) ([]JobPlace, error) {
	rows, err := q.ListCommittedPlacesForJob(ctx, sql.NullInt64{Int64: jobID, Valid: true})
	if err != nil {
		return nil, err
	}
	out := make([]JobPlace, 0, len(rows))
	for _, row := range rows {
		srcID, err := decodeIdentity(row.SrcIdentity)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("op %d", row.ID), err)
		}
		dstID, err := decodeIdentity(row.DstIdentity)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("op %d", row.ID), err)
		}
		out = append(out, JobPlace{Src: row.Src, Dst: row.Dst, SrcID: srcID, DstID: dstID})
	}
	return out, nil
}
