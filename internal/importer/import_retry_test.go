package importer_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func importOnce(t *testing.T, imp *importer.Importer, env *testEnv, id, source string, mode importer.TransferMode) *importer.ImportResult {
	t.Helper()
	res, err := imp.ImportDownload(context.Background(), importer.ImportRequest{
		DownloadID: id, Title: "Arrival.2016.1080p.WEB-DL.x264-GRP",
		SourcePath: source, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: mode,
	})
	if err != nil {
		t.Fatalf("import %s: %v", id, err)
	}
	return res
}

func TestARetryWhoseLibraryCopyIsGoneImportsAgain(t *testing.T) {
	for _, id := range []string{"dl-1", "dl-other"} {
		t.Run(id, func(t *testing.T) {
			env := setupTestEnv(t)
			imp := newTestImporter(env)
			src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
			generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
			first := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeCopy)
			if err := os.Remove(first.DestinationPath); err != nil {
				t.Fatal(err)
			}
			res := importOnce(t, imp, env, id, filepath.Dir(src), importer.TransferModeCopy)
			if res.AlreadyImported || res.Transfer.AlreadyPresent {
				t.Fatal("a retry whose library copy is gone was reported as already imported")
			}
			if !bytes.Equal(readFile(t, res.DestinationPath), readFile(t, src)) {
				t.Fatal("the retry did not restore the library copy")
			}
		})
	}
}

func TestARetryFollowsTheLibraryCopyWhenItWasRenamed(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
	generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
	first := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeCopy)
	renamed := filepath.Join(filepath.Dir(first.DestinationPath), "renamed.mkv")
	if err := os.Rename(first.DestinationPath, renamed); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.WriterDB().Exec(`UPDATE movie_files SET path = ?, relative_path = 'renamed.mkv'`, renamed); err != nil {
		t.Fatal(err)
	}
	res := importOnce(t, imp, env, "dl-1", filepath.Dir(src), importer.TransferModeCopy)
	if !res.AlreadyImported || res.DestinationPath != renamed {
		t.Fatalf("retry after a rename: already=%v dest=%q", res.AlreadyImported, res.DestinationPath)
	}
}

func TestARetryOfASupersededDownloadIsAlreadyImported(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	old := filepath.Join(env.downloadDir, "A", "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, old, 2, env.now.Add(-time.Minute))
	importOnce(t, imp, env, "dl-old", filepath.Dir(old), importer.TransferModeCopy)
	next := filepath.Join(env.downloadDir, "B", "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, next, 3, env.now.Add(-time.Minute))
	upgrade := importOnce(t, imp, env, "dl-new", filepath.Dir(next), importer.TransferModeCopy)
	res := importOnce(t, imp, env, "dl-old", filepath.Dir(old), importer.TransferModeCopy)
	if !res.AlreadyImported {
		t.Fatal("a download an upgrade superseded was imported again")
	}
	if !bytes.Equal(readFile(t, upgrade.DestinationPath), readFile(t, next)) {
		t.Fatal("the upgrade's library file changed")
	}
}

func TestAReusedDownloadDirectoryWithANewVideoIsImported(t *testing.T) {
	env := setupTestEnv(t)
	imp := newTestImporter(env)
	dir := filepath.Join(env.downloadDir, "Arrival")
	first := filepath.Join(dir, "Arrival.2016.720p.WEB-DL.x264-OLD.mkv")
	generateTestVideo(t, first, 2, env.now.Add(-time.Minute))
	importOnce(t, imp, env, "dl-1", dir, importer.TransferModeMove)
	if _, err := os.Lstat(first); !os.IsNotExist(err) {
		t.Fatalf("move left its source: %v", err)
	}
	second := filepath.Join(dir, "Arrival.2016.1080p.WEB-DL.x264-NEW.mkv")
	generateTestVideo(t, second, 3, env.now.Add(-time.Minute))
	want := readFile(t, second)
	res := importOnce(t, imp, env, "dl-2", dir, importer.TransferModeCopy)
	if res.AlreadyImported || res.Transfer.AlreadyPresent {
		t.Fatal("a new video in a reused download directory was reported as already imported")
	}
	if !bytes.Equal(readFile(t, res.DestinationPath), want) {
		t.Fatal("the new video was not imported")
	}
}

func TestASymlinkBelowARootBlocksTheImport(t *testing.T) {
	t.Run("movie folder", func(t *testing.T) {
		env := setupTestEnv(t)
		movieDir := filepath.Join(env.rootDir, "Arrival (2016)")
		real := filepath.Join(env.rootDir, "elsewhere")
		if err := os.Rename(movieDir, real); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, movieDir); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(env.downloadDir, "A", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
		generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
		_, err := newTestImporter(env).ImportDownload(context.Background(), importer.ImportRequest{
			DownloadID: "dl-1", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP",
			SourcePath: filepath.Dir(src), MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeCopy,
		})
		if !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("import = %v, want ErrPathTraversal", err)
		}
		if entries, _ := os.ReadDir(real); len(entries) != 0 {
			t.Fatalf("wrote through the symlinked movie folder: %v", entries)
		}
	})
	t.Run("download path", func(t *testing.T) {
		env := setupTestEnv(t)
		src := filepath.Join(env.downloadDir, "real", "Arrival.2016.1080p.WEB-DL.x264-GRP.mkv")
		generateTestVideo(t, src, 2, env.now.Add(-time.Minute))
		link := filepath.Join(env.downloadDir, "link")
		if err := os.Symlink(filepath.Dir(src), link); err != nil {
			t.Fatal(err)
		}
		_, err := newTestImporter(env).ImportDownload(context.Background(), importer.ImportRequest{
			DownloadID: "dl-1", Title: "Arrival.2016.1080p.WEB-DL.x264-GRP",
			SourcePath: link, MovieID: env.movie.ID, Protocol: domain.ProtocolTorrent, TransferMode: importer.TransferModeMove,
		})
		if !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("import = %v, want ErrPathTraversal", err)
		}
		if _, err := os.Lstat(src); err != nil {
			t.Fatalf("source behind the symlink: %v", err)
		}
	})
}
