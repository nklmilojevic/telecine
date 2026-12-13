package scheduler

import (
	"context"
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
// the video at video, each with a VobSub .sub's .idx index beside it. A
// video that shares its stem with another video in its folder owns none:
// they stay with that video.
func ownedSubtitles(video string) []ownedSubtitle {
	dir, ext := filepath.Dir(video), filepath.Ext(video)
	stem := strings.TrimSuffix(filepath.Base(video), ext)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		name := e.Name()
		if name != filepath.Base(video) && e.Type().IsRegular() && subtitle.IsVideoFile(name, ext) &&
			strings.EqualFold(strings.TrimSuffix(name, filepath.Ext(name)), stem) {
			return nil
		}
	}
	var out []ownedSubtitle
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
		out = append(out, ownedSubtitle{path: sub.Path, tail: suffix + subExt})
		if !strings.EqualFold(subExt, ".sub") {
			continue
		}
		for _, e := range entries {
			if idx := e.Name(); strings.EqualFold(idx, strings.TrimSuffix(name, subExt)+".idx") && e.Type().IsRegular() {
				out = append(out, ownedSubtitle{path: filepath.Join(dir, idx), tail: suffix + filepath.Ext(idx)})
			}
		}
	}
	return out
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
// group afterwards failed.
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
	defer func() { _, _ = g.Close(context.WithoutCancel(ctx)) }()
	g.Rename(from, to)
	for _, s := range subs {
		if dst := filepath.Join(dir, newStem+s.tail); dst != s.path {
			g.Rename(s.path, dst)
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
