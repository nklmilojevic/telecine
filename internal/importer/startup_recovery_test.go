package importer_test

import (
	"context"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/importer"
)

// An unreadable recycle bin setting is reported as itself, not as a failure
// to list the root folders, which recovery still swept.
func TestStartupReportsAnUnreadableRecycleSettingApartFromTheRoots(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	if _, err := env.store.WriterDB().Exec(`INSERT INTO settings (key, value_json, updated_at) VALUES ('tv_mediamanagement', '{not json', '')`); err != nil {
		t.Fatal(err)
	}
	r, err := importer.RecoverAtStartup(ctx, newTestImporter(env, func(c *importer.Config) { c.RecycleBinPath = "" }), t.TempDir())
	if err != nil {
		t.Fatalf("RecoverAtStartup: %v", err)
	}
	if r.RootsErr != nil {
		t.Fatalf("RootsErr = %v; the root folders were listed", r.RootsErr)
	}
	if r.RecycleBinErr == nil || !strings.Contains(r.RecycleBinErr.Error(), "tv_mediamanagement") {
		t.Fatalf("RecycleBinErr = %v; want it to name the tv_mediamanagement setting", r.RecycleBinErr)
	}
}
