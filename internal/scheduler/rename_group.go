package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

// ownedSubtitle is a subtitle file of a video and the tail of its name after
// the video's stem: language, flags and extension, as written.
type ownedSubtitle struct{ path, tail string }

// ownedSubtitles lists the regular subtitle files the scanner assigns to
// the video at video, each with a VobSub .sub's .idx indexes beside it. A
// video that shares its stem with another video in its folder owns none:
// they stay with that video. conflict is why renaming the video would split
// a VobSub from an index, which only a rename that moves the video meets.
func ownedSubtitles(video string) (subs []ownedSubtitle, conflict, err error) {
	dir, ext := filepath.Dir(video), filepath.Ext(video)
	stem := strings.TrimSuffix(filepath.Base(video), ext)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("list the subtitles beside %q: %w", video, err)
	}
	for _, e := range entries {
		name := e.Name()
		if name != filepath.Base(video) && e.Type().IsRegular() && subtitle.IsVideoFile(name, ext) &&
			strings.EqualFold(strings.TrimSuffix(name, filepath.Ext(name)), stem) {
			return nil, nil, nil
		}
	}
	var out []ownedSubtitle
	var vobsubs []ownedSubtitle
	for _, sub := range subtitle.ScanVideoSubtitles(video, nil, subtitle.Settings{}) {
		if sub.Embedded || sub.Path == "" || !isRegular(sub.Path) {
			continue
		}
		name := filepath.Base(sub.Path)
		subExt := filepath.Ext(name)
		suffix, ok := subtitle.SidecarSuffix(stem, strings.TrimSuffix(name, subExt))
		if !ok {
			continue
		}
		s := ownedSubtitle{path: sub.Path, tail: suffix + subExt}
		out = append(out, s)
		if strings.EqualFold(subExt, ".sub") {
			vobsubs = append(vobsubs, s)
		}
	}
	idxs, conflict := vobSubIndexes(dir, entries, vobsubs)
	return append(out, idxs...), conflict, nil
}

// vobSubIndexes gives each .idx index beside a VobSub .sub to that .sub:
// to the one whose stem it has, or else to the one whose stem it has
// ignoring case. An index the planner cannot give to exactly one .sub, or
// whose new name another index of the same .sub would take, is left out and
// returned as the conflict that refuses moving the video, so no .sub is
// moved without one of its indexes.
func vobSubIndexes(dir string, entries []os.DirEntry, subs []ownedSubtitle) (out []ownedSubtitle, conflict error) {
	stemOf := func(name string) string { return strings.TrimSuffix(name, filepath.Ext(name)) }
	owners := func(idx string, match func(a, b string) bool) []ownedSubtitle {
		var out []ownedSubtitle
		for _, sub := range subs {
			if match(stemOf(filepath.Base(sub.path)), stemOf(idx)) {
				out = append(out, sub)
			}
		}
		return out
	}
	taken := make(map[string]string)
	for _, e := range entries {
		idx := e.Name()
		if !strings.EqualFold(filepath.Ext(idx), ".idx") || !e.Type().IsRegular() {
			continue
		}
		owner := owners(idx, func(a, b string) bool { return a == b })
		if len(owner) == 0 {
			owner = owners(idx, strings.EqualFold)
		}
		switch len(owner) {
		case 0:
			continue
		case 1:
		default:
			conflict = cmp.Or(conflict, fmt.Errorf("the VobSub index %q belongs to more than one subtitle", filepath.Join(dir, idx)))
			continue
		}
		tail := stemOf(owner[0].tail) + filepath.Ext(idx)
		if other, ok := taken[tail]; ok {
			conflict = cmp.Or(conflict, fmt.Errorf("the VobSub indexes %q and %q would both be renamed to the same name", filepath.Join(dir, other), filepath.Join(dir, idx)))
			continue
		}
		taken[tail] = idx
		out = append(out, ownedSubtitle{path: filepath.Join(dir, idx), tail: tail})
	}
	return out, conflict
}

func isRegular(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// nameBudget is the extension a video's new name is rendered with so that
// each of its subtitles, named after it, fits the same limits: ext itself,
// or a placeholder as long as the longest subtitle tail.
func nameBudget(ext string, subs []ownedSubtitle) string {
	n := len(ext)
	for _, s := range subs {
		n = max(n, len(s.tail))
	}
	if n == len(ext) {
		return ext
	}
	return "." + strings.Repeat("_", n-1)
}

// withExtension replaces the extension budget a path was rendered with by
// ext. It refuses a path whose file name the budget left without a stem.
func withExtension(rendered, budget, ext string) (string, error) {
	path := strings.TrimSuffix(rendered, budget)
	if path == "" || strings.HasSuffix(path, string(filepath.Separator)) {
		return "", fmt.Errorf("the naming format leaves no room for a file name in %q beside its subtitles", filepath.Dir(rendered))
	}
	return path + ext, nil
}

// renameWithSubtitles renames the library video at from to to, and each of
// subs to the new stem with its tail, as one journal group. commit writes
// the catalog in the group's commit transaction, so a crash before it
// renames every file back and a crash after it leaves them all renamed.
// committed reports whether the commit landed, even when finishing the
// group afterwards failed. A subtitle is renamed as an ancillary file: if
// rollback cannot rename it back because its old name was taken, it stays
// at its new name rather than keeping the video from rolling back, and the
// returned error says so.
func renameWithSubtitles(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, from, to string, subs []ownedSubtitle, commit func(q *sqlc.Queries) error) (committed bool, err error) {
	dir := filepath.Dir(to)
	newStem := strings.TrimSuffix(filepath.Base(to), filepath.Ext(to))
	for _, s := range subs {
		if owner, ok := claimedSubtitle(dir, newStem+s.tail, newStem, from, to); ok {
			return false, fmt.Errorf("%w: subtitle %q would belong to %q", fsjournal.ErrDestinationExists, filepath.Join(dir, newStem+s.tail), owner)
		}
	}
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		return false, err
	}
	defer func() {
		report, cerr := g.Close(context.WithoutCancel(ctx))
		if err == nil {
			return
		}
		// A subtitle rollback could not put back is left at its new name
		// and closed: this is the only place that says where it is.
		for _, p := range report.Problems {
			err = errors.Join(err, errors.New(p.String()))
		}
		if cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()
	g.Rename(from, to)
	for _, s := range subs {
		if dst := filepath.Join(dir, newStem+s.tail); dst != s.path {
			// A subtitle has no catalog row: one that cannot be renamed
			// back must not keep the video from being.
			g.Rename(s.path, dst, fsjournal.Ancillary())
		}
	}
	if err := g.Intend(ctx); err != nil {
		return false, err
	}
	if err := g.Apply(ctx); err != nil {
		return false, err
	}
	if err := g.Commit(ctx, commit); err != nil {
		return false, err
	}
	_, err = g.Finish(ctx)
	return true, err
}

// claimedSubtitle returns a video in dir, other than from and to, that the
// scanner would give the subtitle named name instead of a video named
// stem: one whose longer stem also matches it.
func claimedSubtitle(dir, name, stem, from, to string) (string, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	subStem := strings.TrimSuffix(name, filepath.Ext(name))
	for _, e := range entries {
		video := filepath.Join(dir, e.Name())
		if video == from || video == to || e.Type()&fs.ModeType != 0 || !subtitle.IsVideoFile(e.Name(), filepath.Ext(to)) {
			continue
		}
		vstem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		if len(strings.ToLower(vstem)) <= len(strings.ToLower(stem)) {
			continue
		}
		if _, ok := subtitle.SidecarSuffix(vstem, subStem); ok {
			return video, true
		}
	}
	return "", false
}

// settleRenames finishes or undoes the earlier file operations of the media
// lock holds. It fails when the journal kept a file it could not finish or
// undo, because the catalog then does not say where that file is.
func settleRenames(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock) error {
	report, err := j.Settle(ctx, lock)
	if err != nil {
		return err
	}
	if len(report.Problems) == 0 {
		return nil
	}
	kept := make([]string, len(report.Problems))
	for i, p := range report.Problems {
		kept[i] = p.String()
	}
	return fmt.Errorf("finish earlier file operations of %s: %s", lock.Media(), strings.Join(kept, "; "))
}
