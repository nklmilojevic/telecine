package importer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
)

// A restore of a legacy move whose rollback keeps the folder, because
// another folder took its path meanwhile, stops the start with an error;
// the kept folder, whose op the journal has closed, is still in the start's
// problems, or nothing would ever name it.
func TestStartupReportsTheFolderARestoreRollbackKept(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	dest := filepath.Join(e.movies, "Arrival")
	e.write("movies/Arrival/Arrival.mkv", "video")
	e.addMovie(orig)
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest,
		SourceDev: dev, SourceIno: ino, HasSourceIdentity: true, DestDev: dev, DestIno: ino, HasDestIdentity: true})

	renames := 0
	fsys := hookfs.New(func(op, from, to string) error {
		if op != "rename" || filepath.Dir(from) != e.movies {
			return nil
		}
		renames++
		if renames != 1 || from != dest || to != orig {
			return nil
		}
		// The restore's rename happens but reports a failure, and another
		// folder takes the path the rollback would put it back at.
		if err := os.Rename(from, to); err != nil {
			return err
		}
		if err := os.Mkdir(dest, 0o750); err != nil {
			return err
		}
		return errors.New("injected failure after the rename")
	})
	imp := New(e.st, nil, nil, Config{RootFolders: []string{e.movies, e.tv}, FS: fsys})
	r, err := RecoverAtStartup(e.ctx, imp, e.dataDir)
	if err == nil {
		t.Fatal("startup succeeded; want the failed restore reported")
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
	for _, p := range r.Problems {
		if strings.Contains(p.Reason, "kept") && strings.Contains(p.Reason, orig) {
			return
		}
	}
	t.Fatalf("problems = %+v (err %v); want the folder the rollback kept at %q", r.Problems, err, orig)
}
