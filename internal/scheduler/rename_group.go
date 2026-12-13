package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

// renameWithSubtitles renames the library video at from to to, and each
// subtitle it owns to the new name, as one journal group. commit writes the
// catalog in the group's commit transaction, so a crash before it renames
// every file back and a crash after it leaves them all renamed.
func renameWithSubtitles(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, from, to string, commit func(q *sqlc.Queries) error) error {
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		return err
	}
	defer func() { _, _ = g.Close(context.WithoutCancel(ctx)) }()
	g.Rename(from, to)
	for _, sub := range subtitleRenames(from, to) {
		g.Rename(sub.from, sub.to)
	}
	if err := g.Intend(ctx); err != nil {
		return err
	}
	if err := g.Apply(ctx); err != nil {
		return err
	}
	if err := g.Commit(ctx, commit); err != nil {
		return err
	}
	_, err = g.Finish(ctx)
	return err
}

type fileRename struct{ from, to string }

// subtitleRenames pairs each regular subtitle file owned by the video at
// from with its name beside to: the new stem followed by the subtitle's
// language and flag suffix.
func subtitleRenames(from, to string) []fileRename {
	oldStem := strings.TrimSuffix(filepath.Base(from), filepath.Ext(from))
	newStem := strings.TrimSuffix(filepath.Base(to), filepath.Ext(to))
	var out []fileRename
	for _, sub := range subtitle.ScanVideoSubtitles(from, nil, subtitle.Settings{}) {
		if sub.Embedded || sub.Path == "" {
			continue
		}
		if info, err := os.Lstat(sub.Path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		name := filepath.Base(sub.Path)
		ext := filepath.Ext(name)
		suffix, ok := importer.TrimCaseFoldStemPrefix(strings.TrimSuffix(name, ext), oldStem)
		if !ok {
			continue
		}
		if dst := filepath.Join(filepath.Dir(to), newStem+suffix+ext); dst != sub.Path {
			out = append(out, fileRename{from: sub.Path, to: dst})
		}
	}
	return out
}
