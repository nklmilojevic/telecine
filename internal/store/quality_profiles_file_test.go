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
