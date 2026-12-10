package radarrimport_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/radarrimport"
	"github.com/nklmilojevic/telecine/internal/sqliteuri"
)

func TestReadSQLiteDBPathWithURLCharacters(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "Radarr media #1.db")
	db, err := sql.Open("sqlite", sqliteuri.File(path, nil))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `CREATE TABLE Tags (Id INTEGER PRIMARY KEY, Label TEXT); INSERT INTO Tags VALUES (1, 'sourced');`)
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("seed Radarr database: exec=%v, close=%v", err, closeErr)
	}
	snap, err := radarrimport.ReadSQLiteDB(ctx, path, "", false)
	if err != nil || len(snap.Tags) != 1 || snap.Tags[0].Label != "sourced" {
		t.Fatalf("read tags from local file, got %v, err=%v", snap.Tags, err)
	}
}
