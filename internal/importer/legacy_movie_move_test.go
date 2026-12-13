package importer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const legacyMoveKey = legacyMovieMovePrefix + "1"

// addMovie catalogues movie 1 at path.
func (e *legacyEnv) addMovie(path string) {
	e.t.Helper()
	qp, err := e.st.WriteQueries().CreateQualityProfile(e.ctx, sqlc.CreateQualityProfileParams{
		Name: "HD", ItemsJson: "[]", LanguageID: int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.st.WriteQueries().CreateMovie(e.ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, Title: "Arrival", Year: 2016,
		Status: string(domain.MovieStatusReleased), MinimumAvailability: string(domain.MovieStatusReleased),
		Path: path, RootFolderPath: filepath.Dir(path), QualityProfileID: qp.ID,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *legacyEnv) saveMove(rec legacyMovieMove) {
	e.t.Helper()
	raw, err := json.Marshal(rec)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.st.WriteQueries().UpsertSetting(e.ctx, sqlc.UpsertSettingParams{Key: legacyMoveKey, ValueJson: string(raw)}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *legacyEnv) dirID(path string) (uint64, uint64) {
	e.t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		e.t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		e.t.Fatal("no device and inode")
	}
	return uint64(st.Dev), uint64(st.Ino) //nolint:unconvert // Dev/Ino widths differ across darwin and linux
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || string(b) != want {
		t.Fatalf("%s = %q, %v; want %q", path, b, err, want)
	}
}

func TestStartupUndoesAnUncommittedLegacyDirectMove(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	dest := filepath.Join(e.movies, "Arrival")
	e.write("movies/Arrival/Arrival.mkv", "video")
	e.addMovie(orig)
	dev, ino := e.dirID(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "direct_rename", OriginalPath: orig, DestPath: dest,
		SourceDev: dev, SourceIno: ino, HasSourceIdentity: true, DestDev: dev, DestIno: ino, HasDestIdentity: true})

	if r := e.startup(""); len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
	if exists(t, dest) || !e.keyGone(legacyMoveKey) {
		t.Fatalf("dest left = %v, record gone = %v", exists(t, dest), e.keyGone(legacyMoveKey))
	}
}

func TestStartupRemovesTheStagedSourceOfACommittedLegacyCrossDeviceMove(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	staging := filepath.Join(e.movies, ".telecine-moving-1")
	dest := filepath.Join(e.tv, "Arrival (2016)")
	e.write("movies/.telecine-moving-1/Arrival.mkv", "video")
	e.write("movies/.telecine-moving-1/extras/trailer.mkv", "trailer")
	e.write("movies/.telecine-moving-1/notes.txt", "staged only")
	e.write("tv/Arrival (2016)/Arrival.mkv", "video")
	e.write("tv/Arrival (2016)/extras/trailer.mkv", "trailer")
	e.write("tv/Arrival (2016)/notes.txt", "changed at the destination")
	e.addMovie(dest)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: orig, StagingPath: staging, DestPath: dest})

	r := e.startup("")
	if len(r.Problems) != 2 {
		t.Fatalf("problems = %+v; want the unmatched file and its directory kept", r.Problems)
	}
	if exists(t, filepath.Join(staging, "Arrival.mkv")) || exists(t, filepath.Join(staging, "extras")) {
		t.Fatal("a staged file whose content is at the destination was kept")
	}
	assertFile(t, filepath.Join(staging, "notes.txt"), "staged only")
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "video")
	if !e.keyGone(legacyMoveKey) {
		t.Fatal("the record was not converted")
	}
}

func TestStartupRestoresTheSourceAndRemovesCopiesOfAnUncommittedLegacyCrossDeviceMove(t *testing.T) {
	e := newLegacyEnv(t)
	orig := filepath.Join(e.movies, "Arrival (2016)")
	staging := filepath.Join(e.movies, ".telecine-moving-1")
	dest := filepath.Join(e.tv, "Arrival (2016)")
	destStaging := filepath.Join(e.tv, ".telecine-dest-1")
	e.write("movies/.telecine-moving-1/Arrival.mkv", "video")
	e.write("tv/.telecine-dest-1/Arrival.mkv", "video")
	e.write("tv/Arrival (2016)/Arrival.mkv", "someone else's")
	e.addMovie(orig)
	srcDev, srcIno := e.dirID(staging)
	stageDev, stageIno := e.dirID(destStaging)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: orig, StagingPath: staging, DestStagingPath: destStaging, DestPath: dest,
		SourceDev: srcDev, SourceIno: srcIno, HasSourceIdentity: true, DestStageDev: stageDev, DestStageIno: stageIno, HasDestStageIdentity: true})

	if r := e.startup(""); len(r.Problems) != 0 {
		t.Fatalf("problems = %+v", r.Problems)
	}
	assertFile(t, filepath.Join(orig, "Arrival.mkv"), "video")
	if exists(t, staging) || exists(t, destStaging) {
		t.Fatalf("staging left = %v, destination staging left = %v", exists(t, staging), exists(t, destStaging))
	}
	// The destination was never recorded as the move's copy.
	assertFile(t, filepath.Join(dest, "Arrival.mkv"), "someone else's")
	if !e.keyGone(legacyMoveKey) {
		t.Fatal("the record was not converted")
	}
}

func TestStartupKeepsALegacyMoveRecordItCannotRead(t *testing.T) {
	e := newLegacyEnv(t)
	e.saveMove(legacyMovieMove{MovieID: 1, Mode: "cross_device", OriginalPath: filepath.Join(e.movies, "A"), StagingPath: "/elsewhere/.telecine-moving-1", DestPath: filepath.Join(e.tv, "A")})

	if r := e.startup(""); len(r.Problems) != 1 || r.Problems[0].Path != legacyMoveKey {
		t.Fatalf("problems = %+v", r.Problems)
	}
	if e.keyGone(legacyMoveKey) {
		t.Fatal("an unreadable record was dropped")
	}
}
