package bazarrimport

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

func TestApplySnapshotKeepsStoredOpenSubtitlesAccount(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	kind := subtitle.ProviderKindOpenSubtitles
	service := subtitle.NewService(st, nil, nil, nil)
	if _, err := service.UpdateProvider(ctx, kind, true, 1, []byte(`{"baseUrl":"https://subtitles.example/api/v1","apiKey":"fixture-key","username":"alice","password":"fixture-password"}`)); err != nil {
		t.Fatal(err)
	}
	before, err := st.ReadQueries().GetSubtitleProviderByKind(ctx, string(kind))
	if err != nil {
		t.Fatal(err)
	}
	for _, dryRun := range []bool{true, false} {
		snap := &Snapshot{Providers: []BazarrProvider{{Kind: kind, Enabled: true, Priority: 1, OpenSubtitlesPatch: &OpenSubtitlesPatch{Username: "bob"}}}}
		report, err := applySnapshot(ctx, st, snap, dryRun)
		if err != nil || report.Counts.Providers.Skipped != 1 || !strings.Contains(strings.Join(report.Warnings, "\n"), "endpoint and account") {
			t.Fatalf("dryRun=%t: provider counts=%+v, err=%v", dryRun, report.Counts.Providers, err)
		}
		after, err := st.ReadQueries().GetSubtitleProviderByKind(ctx, string(kind))
		if err != nil || after != before {
			t.Fatalf("dryRun=%t: conflicting provider update changed stored settings, err=%v", dryRun, err)
		}
	}
}
