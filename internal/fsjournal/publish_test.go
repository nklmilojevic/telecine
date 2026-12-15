package fsjournal_test

import (
	"context"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/faultfs"
)

func TestCopyPublishesByLinkWhereNoReplaceRenameIsUnsupported(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	ffs := faultfs.New("/downloads")
	ffs.NoRenameNoReplace = true
	ffs.WriteFile("/library/.keep", nil)
	ffs.WriteFile("/downloads/movie.mkv", []byte("release"))
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(movieID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	// The group is a download job's import; file_ops.job_id references it.
	if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO download_jobs
		(id, client_id, download_id, origin, media_type, state, added_at, created_at, updated_at)
		VALUES (7, 1, 'MOVIE', 'grab', 'movie', 'importing', '', '', '')`); err != nil {
		t.Fatal(err)
	}
	j := fsjournal.New(st, ffs, fsjournal.WithRoots("/library", "/downloads"), fsjournal.WithClock(func() time.Time { return time.Unix(0, 0) }))
	g, err := j.Begin(ctx, lock, 7)
	if err != nil {
		t.Fatal(err)
	}
	g.Place("/downloads/movie.mkv", "/library/Movie/Movie.mkv", fsjournal.PlaceLink)
	if err := g.Intend(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(ctx); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if err := g.Commit(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	tree := ffs.Tree()
	if tree["/library/Movie/Movie.mkv"].Content != sha("release") {
		t.Fatalf("tree = %v", tree)
	}
	if _, ok := tree["/library/Movie/Movie.mkv"+fsjournal.TempFileSuffix]; ok {
		t.Fatal("temp file left after publishing")
	}
	var jobID int64
	if err := st.ReaderDB().QueryRow(`SELECT job_id FROM file_ops`).Scan(&jobID); err != nil || jobID != 7 {
		t.Fatalf("job_id = %d, %v", jobID, err)
	}
}
