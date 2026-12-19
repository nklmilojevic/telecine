package store_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func hasProfiles(t *testing.T, dbPath string) (movie, series bool) {
	t.Helper()
	ctx := context.Background()
	movie, err := store.HasQualityProfileInFile(ctx, dbPath, domain.MediaTypeMovie)
	if err != nil {
		t.Fatalf("movie profiles: %v", err)
	}
	series, err = store.HasQualityProfileInFile(ctx, dbPath, domain.MediaTypeSeries)
	if err != nil {
		t.Fatalf("series profiles: %v", err)
	}
	return movie, series
}

// The check reads a database's quality profiles by media type without
// creating the file.
func TestHasQualityProfileInFileReadsProfilesByMediaType(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "telecine.db")
	if movie, series := hasProfiles(t, missing); movie || series {
		t.Fatalf("missing database: movie=%v series=%v; want none", movie, series)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("missing database after the check: %v; want it not created", err)
	}

	s, dbPath := openTestStore(t)
	if movie, series := hasProfiles(t, dbPath); movie || series {
		t.Fatalf("empty database: movie=%v series=%v; want none", movie, series)
	}
	if _, err := s.WriteQueries().CreateQualityProfileWithMediaType(context.Background(), sqlc.CreateQualityProfileWithMediaTypeParams{
		Name: "HD", MediaType: string(domain.MediaTypeSeries), Cutoff: 1, ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if movie, series := hasProfiles(t, dbPath); movie || !series {
		t.Fatalf("a series profile: movie=%v series=%v; want series only", movie, series)
	}
}

// A database from before profiles had a media type has them scoped as its
// migration will: a profile only series use is a series profile, any
// other a movie profile.
func TestHasQualityProfileInFileScopesUnscopedProfilesAsTheirMigrationWill(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "telecine.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE quality_profiles (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE)`,
		`CREATE TABLE movies (id INTEGER PRIMARY KEY, quality_profile_id INTEGER NOT NULL)`,
		`CREATE TABLE series (id INTEGER PRIMARY KEY, quality_profile_id INTEGER NOT NULL)`,
		`INSERT INTO quality_profiles (id, name) VALUES (1, 'TV')`,
		`INSERT INTO series (id, quality_profile_id) VALUES (1, 1)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if movie, series := hasProfiles(t, dbPath); movie || !series {
		t.Fatalf("a profile only series use: movie=%v series=%v; want series only", movie, series)
	}
	if _, err := db.Exec(`INSERT INTO movies (id, quality_profile_id) VALUES (1, 1)`); err != nil {
		t.Fatal(err)
	}
	if movie, series := hasProfiles(t, dbPath); !movie || series {
		t.Fatalf("a profile movies use too: movie=%v series=%v; want movie only", movie, series)
	}
	_ = db.Close()
}

// A database left with its last writes in an uncheckpointed WAL and no
// -shm, as a crash leaves it, has those profiles read without the check
// creating a -shm or changing the WAL.
func TestHasQualityProfileInFileReadsAnOfflineWALWithoutCreatingSidecars(t *testing.T) {
	s, livePath := openTestStore(t)
	if _, err := s.WriteQueries().CreateQualityProfileWithMediaType(context.Background(), sqlc.CreateQualityProfileWithMediaTypeParams{
		Name: "HD", MediaType: string(domain.MediaTypeSeries), Cutoff: 1, ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1,
	}); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "telecine.db")
	for _, suffix := range []string{"", "-wal"} {
		b, err := os.ReadFile(livePath + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dbPath+suffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wal, err := os.ReadFile(dbPath + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if len(wal) == 0 {
		t.Fatal("the copied WAL is empty; want the profile uncheckpointed")
	}

	if movie, series := hasProfiles(t, dbPath); movie || !series {
		t.Fatalf("a series profile in the WAL: movie=%v series=%v; want series only", movie, series)
	}
	if _, err := os.Stat(dbPath + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("-shm after the check: %v; want it not created", err)
	}
	after, err := os.ReadFile(dbPath + "-wal")
	if err != nil {
		t.Fatalf("WAL after the check: %v", err)
	}
	if string(after) != string(wal) {
		t.Fatal("the check changed the WAL")
	}
}

// A database reached through a symlink keeps its WAL next to the file the
// link names, where SQLite looks for it: profiles still in that WAL are
// read, and no -shm is created beside either name.
func TestHasQualityProfileInFileReadsTheWALOfASymlinkedDatabase(t *testing.T) {
	s, livePath := openTestStore(t)
	if _, err := s.WriteQueries().CreateQualityProfileWithMediaType(context.Background(), sqlc.CreateQualityProfileWithMediaTypeParams{
		Name: "HD", MediaType: string(domain.MediaTypeSeries), Cutoff: 1, ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1,
	}); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "real.db")
	for _, suffix := range []string{"", "-wal"} {
		b, err := os.ReadFile(livePath + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dbPath+suffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(t.TempDir(), "telecine.db")
	if err := os.Symlink(dbPath, link); err != nil {
		t.Fatal(err)
	}

	if movie, series := hasProfiles(t, link); movie || !series {
		t.Fatalf("a series profile in the WAL behind a symlink: movie=%v series=%v; want series only", movie, series)
	}
	for _, shm := range []string{dbPath + "-shm", link + "-shm"} {
		if _, err := os.Stat(shm); !os.IsNotExist(err) {
			t.Fatalf("%s after the check: %v; want it not created", shm, err)
		}
	}
}

// The profile the offline-WAL check finds is in the WAL alone: with the
// WAL truncated and auto-checkpointing off before it is written, a copy of
// the main file without its WAL has no profile, and the same main file
// with its WAL has it, read without creating a -shm or changing the WAL.
func TestHasQualityProfileInFileFindsAProfileOnlyItsOfflineWALHolds(t *testing.T) {
	ctx := context.Background()
	s, livePath := openTestStore(t)
	for _, pragma := range []string{`PRAGMA wal_autocheckpoint = 0`, `PRAGMA wal_checkpoint(TRUNCATE)`} {
		if _, err := s.WriterDB().ExecContext(ctx, pragma); err != nil {
			t.Fatalf("%s: %v", pragma, err)
		}
	}
	if _, err := s.WriteQueries().CreateQualityProfileWithMediaType(ctx, sqlc.CreateQualityProfileWithMediaTypeParams{
		Name: "HD", MediaType: string(domain.MediaTypeSeries), Cutoff: 1, ItemsJson: "[]", FormatItemsJson: "[]", LanguageID: 1,
	}); err != nil {
		t.Fatal(err)
	}
	mainOnly := filepath.Join(t.TempDir(), "telecine.db")
	dbPath := filepath.Join(t.TempDir(), "telecine.db")
	copyFile := func(from, to string) {
		t.Helper()
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(livePath, mainOnly)
	copyFile(livePath, dbPath)
	copyFile(livePath+"-wal", dbPath+"-wal")

	if movie, series := hasProfiles(t, mainOnly); movie || series {
		t.Fatalf("the main file without its WAL: movie=%v series=%v; want no profile", movie, series)
	}
	wal, err := os.ReadFile(dbPath + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if movie, series := hasProfiles(t, dbPath); movie || !series {
		t.Fatalf("a series profile only in the WAL: movie=%v series=%v; want series only", movie, series)
	}
	if _, err := os.Stat(dbPath + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("-shm after the check: %v; want it not created", err)
	}
	after, err := os.ReadFile(dbPath + "-wal")
	if err != nil {
		t.Fatalf("WAL after the check: %v", err)
	}
	if string(after) != string(wal) {
		t.Fatal("the check changed the WAL")
	}
}
