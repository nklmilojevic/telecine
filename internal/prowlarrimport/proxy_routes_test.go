package prowlarrimport_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/prowlarrimport"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestApplySnapshotKeepsStoredIndexerProxyRoute(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		edit                     func(*prowlarrimport.Snapshot)
		indexerSkips, proxySkips int
	}{
		{
			name: "same route allows indexer priority and proxy timeout updates",
			edit: func(s *prowlarrimport.Snapshot) { s.IndexerProxies[1].RequestTimeout = 30 },
		},
		{
			name:       "proxy endpoint is kept for an existing indexer outside the import",
			edit:       func(s *prowlarrimport.Snapshot) { s.Indexers = nil; s.IndexerProxies[1].Port = 8192 },
			proxySkips: 1,
		},
		{
			name:         "proxy tags are kept when they would change the selected proxy",
			edit:         func(s *prowlarrimport.Snapshot) { s.IndexerProxies[0].Tags = []int64{10} },
			indexerSkips: 1,
			proxySkips:   1,
		},
		{
			name:         "indexer tags are kept when they would change the selected proxy",
			edit:         func(s *prowlarrimport.Snapshot) { s.Indexers[0].Tags = []int64{10, 20} },
			indexerSkips: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, _ := openTempStore(t)
			const key = "stored-test-key"
			settings := domain.NewznabSettings{BaseURL: "https://indexer.example", APIKey: key}
			snap := prowlarrimport.Snapshot{
				Tags: []domain.Tag{{ID: 10, Label: "primary"}, {ID: 20, Label: "secondary"}},
				Indexers: []domain.IndexerConfig{{
					Name: "Indexer", Kind: domain.IndexerKindNewznab, Settings: settings, Priority: 25, Tags: []int64{10},
				}},
				IndexerProxies: []domain.IndexerProxyConfig{
					{Name: "Secondary", Kind: domain.IndexerProxyKindFlareSolverr, Host: "secondary.example", Port: 8191, Tags: []int64{20}},
					{Name: "Primary", Kind: domain.IndexerProxyKindFlareSolverr, Host: "primary.example", Port: 8191, Tags: []int64{10}},
				},
			}
			apply := func(dryRun bool) *prowlarrimport.Report {
				t.Helper()
				rep, err := prowlarrimport.ApplySnapshot(ctx, st, snap, prowlarrimport.Options{DryRun: dryRun})
				if err != nil {
					t.Fatal(err)
				}
				return rep
			}
			apply(false)
			before, err := st.ReadQueries().ListIndexerProxies(ctx)
			if err != nil || len(before) != 2 {
				t.Fatalf("expected two stored proxies, got %d, err=%v", len(before), err)
			}
			beforeIndexers, err := st.ReadQueries().ListIndexers(ctx)
			if err != nil || len(beforeIndexers) != 1 {
				t.Fatalf("expected one stored indexer, got %d, err=%v", len(beforeIndexers), err)
			}
			settings.APIKey = ""
			snap.Indexers[0].Settings = settings
			snap.Indexers[0].Priority = 30
			snap.MaskedSecretFields = []prowlarrimport.MaskedCredentialProvider{{Kind: "indexer", Name: "Indexer", MaskedFields: []string{"apiKey"}}}
			tc.edit(&snap)
			for _, dryRun := range []bool{true, false} {
				rep := apply(dryRun)
				if rep.Counts.Indexers.Skipped != tc.indexerSkips || rep.Counts.IndexerProxies.Skipped != tc.proxySkips {
					t.Fatalf("dry run %t: unexpected import counts: %+v", dryRun, rep.Counts)
				}
				if dryRun {
					if rows, err := st.ReadQueries().ListIndexers(ctx); err != nil || !slices.Equal(rows, beforeIndexers) {
						t.Fatalf("dry run changed stored indexers or readback failed: %v", err)
					}
					if rows, err := st.ReadQueries().ListIndexerProxies(ctx); err != nil || !slices.Equal(rows, before) {
						t.Fatalf("dry run changed stored proxies or readback failed: %v", err)
					}
				}
			}
			ix, err := st.ReadQueries().ListIndexers(ctx)
			if err != nil || len(ix) != 1 {
				t.Fatalf("expected one stored indexer, got %d, err=%v", len(ix), err)
			}
			wantPriority := int64(25)
			if len(snap.Indexers) != 0 && tc.indexerSkips == 0 {
				wantPriority = 30
			}
			gotSettings, err := domain.UnmarshalIndexerSettings(domain.IndexerKindNewznab, []byte(ix[0].SettingsJson))
			got, ok := gotSettings.(domain.NewznabSettings)
			if err != nil || !ok || got.APIKey != key || ix[0].TagsJson != `[10]` || ix[0].Priority != wantPriority {
				t.Fatalf("indexer did not keep its key and route with priority %d, err=%v", wantPriority, err)
			}
			after, err := st.ReadQueries().ListIndexerProxies(ctx)
			if err != nil || len(after) != len(before) {
				t.Fatalf("expected two stored proxies after reimport, got %d, err=%v", len(after), err)
			}
			if tc.proxySkips != 0 && (after[0] != before[0] || after[1] != before[1]) {
				t.Fatal("a skipped proxy update changed the stored proxies")
			}
			if snap.IndexerProxies[1].RequestTimeout != 0 && after[1].SettingsJson == before[1].SettingsJson {
				t.Fatal("same-route proxy timeout update was not applied")
			}
		})
	}
}

func TestApplySnapshotSkipsIndexerDependingOnRejectedProxy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		proxyName string
		tags      []int64
	}{
		{"global proxy", "Rejected", nil},
		{"tagged proxy", "Rejected", []int64{10}},
		{"unnamed global proxy", "", nil},
		{"unnamed tagged proxy", " ", []int64{10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, _ := openTempStore(t)
			for _, id := range tc.tags {
				if _, err := st.WriteQueries().InsertTagWithID(ctx, sqlc.InsertTagWithIDParams{ID: id, Label: "proxy"}); err != nil {
					t.Fatal(err)
				}
			}
			tagsJSON, err := json.Marshal(tc.tags)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
				Name: "Stored", Kind: string(domain.IndexerKindNewznab), TagsJson: string(tagsJSON),
				SettingsJson: `{"baseUrl":"https://stored.example","apiKey":"stored-test-key"}`,
			}); err != nil {
				t.Fatal(err)
			}
			snap := prowlarrimport.Snapshot{
				Tags: []domain.Tag{{ID: 10, Label: "proxy"}},
				Indexers: []domain.IndexerConfig{{
					Name: "Dependent", Kind: domain.IndexerKindNewznab, Tags: tc.tags,
					Settings: domain.NewznabSettings{BaseURL: "https://dependent.example", APIKey: "incoming-test-key"},
				}},
				IndexerProxies: []domain.IndexerProxyConfig{{
					Name: tc.proxyName, Kind: domain.IndexerProxyKindFlareSolverr, Host: "proxy.example", Port: 8191, Tags: tc.tags,
				}},
			}
			wantCreated := 0
			if len(tc.tags) > 0 {
				snap.Indexers = append(snap.Indexers, domain.IndexerConfig{
					Name: "Independent", Kind: domain.IndexerKindNewznab,
					Settings: domain.NewznabSettings{BaseURL: "https://independent.example"},
				})
				wantCreated = 1
			}
			for _, dryRun := range []bool{true, false} {
				rep, err := prowlarrimport.ApplySnapshot(ctx, st, snap, prowlarrimport.Options{DryRun: dryRun})
				if err != nil {
					t.Fatal(err)
				}
				if rep.Counts.IndexerProxies.Skipped != 1 || rep.Counts.Indexers.Skipped != 1 || rep.Counts.Indexers.Created != wantCreated {
					t.Fatalf("dry run %t: unexpected import counts: %+v", dryRun, rep.Counts)
				}
				if !strings.Contains(strings.Join(rep.Warnings, "\n"), `skipped indexer "Dependent": its requested proxy route could not be applied`) {
					t.Fatalf("dry run %t: missing dependent indexer warning: %v", dryRun, rep.Warnings)
				}
				wantNames := []string{"Stored"}
				if !dryRun && wantCreated > 0 {
					wantNames = append(wantNames, "Independent")
				}
				rows, err := st.ReadQueries().ListIndexers(ctx)
				if err != nil {
					t.Fatal(err)
				}
				names := make([]string, 0, len(rows))
				for _, row := range rows {
					names = append(names, row.Name)
				}
				slices.Sort(names)
				slices.Sort(wantNames)
				if !slices.Equal(names, wantNames) {
					t.Fatalf("dry run %t: stored indexers = %v, want %v", dryRun, names, wantNames)
				}
				if rows, err := st.ReadQueries().ListIndexerProxies(ctx); err != nil || len(rows) != 0 {
					t.Fatalf("dry run %t: expected no stored proxies, count=%d err=%v", dryRun, len(rows), err)
				}
			}
		})
	}
}

func TestApplySnapshotUpdatesIndexerAtExplicitDefaultPort(t *testing.T) {
	ctx := context.Background()
	st, _ := openTempStore(t)
	snap := prowlarrimport.Snapshot{Indexers: []domain.IndexerConfig{{
		Name: "Indexer", Kind: domain.IndexerKindNewznab, Priority: 25,
		Settings: domain.NewznabSettings{BaseURL: "https://indexer.example", APIKey: "stored-test-key"},
	}}}
	if _, err := prowlarrimport.ApplySnapshot(ctx, st, snap, prowlarrimport.Options{}); err != nil {
		t.Fatal(err)
	}
	snap.Indexers[0].Priority = 30
	snap.Indexers[0].Settings = domain.NewznabSettings{BaseURL: "https://indexer.example:443", APIKey: "********"}
	rep, err := prowlarrimport.ApplySnapshot(ctx, st, snap, prowlarrimport.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts.Indexers.Updated != 1 {
		t.Fatalf("expected indexer update, got %+v", rep.Counts.Indexers)
	}
	rows, err := st.ReadQueries().ListIndexers(ctx)
	if err != nil || len(rows) != 1 || rows[0].Priority != 30 {
		t.Fatalf("expected stored indexer with updated priority, count=%d err=%v", len(rows), err)
	}
}
