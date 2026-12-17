package importer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// A subtitle that an import which never committed published at a legacy
// transfer's destination is not that transfer installed: recovery rolls the
// placement back, so the transfer keeps its download.
func TestStartupKeepsALegacySubtitleTransferAnUncommittedImportSeemedToInstall(t *testing.T) {
	e := newLegacyEnv(t)
	source := e.write("downloads/S/episode.en.srt", "english")
	dest := filepath.Join(e.tv, "Severance", "Season 1", "Severance - S01E01.en.srt")
	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("english"))
	payload, err := json.Marshal([]map[string]string{{"sourcePath": source, "destPath": dest, "sourceSha256": hex.EncodeToString(sum[:])}})
	if err != nil {
		t.Fatal(err)
	}
	key := "tv:pending_sidecars:1:1:SEV"
	if _, err := e.st.WriteQueries().UpsertMetadataCache(e.ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey: key, PayloadJson: string(payload), FetchedAt: time.Now().Format(time.RFC3339), ExpiresAt: "9999-12-31T23:59:59Z",
	}); err != nil {
		t.Fatal(err)
	}

	// A later manual import placed the same subtitle and crashed before
	// its commit.
	lock, err := fsjournal.LockMedia(e.ctx, e.st, fsjournal.Series(1))
	if err != nil {
		t.Fatal(err)
	}
	g, err := fsjournal.New(e.st, fsjournal.OS{}, fsjournal.WithRoots(e.tv, e.dl)).Begin(e.ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Place(source, dest, fsjournal.PlaceCopy)
	if err := g.Intend(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(e.ctx); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	if !exists(t, dest) {
		t.Fatal("the uncommitted import did not publish the subtitle")
	}

	e.startup("")
	if exists(t, dest) {
		t.Fatal("recovery kept the placement of an import that never committed")
	}
	if pending, err := LegacySubtitleTransfersPending(e.ctx, e.st, 1, "SEV"); err != nil || !pending {
		t.Fatalf("legacy transfer pending = %v, %v; want it kept, the subtitle is not installed", pending, err)
	}
	if !exists(t, source) {
		t.Fatal("startup removed the subtitle from the download")
	}
}
