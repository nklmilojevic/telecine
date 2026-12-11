package radarrimport_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/radarrimport"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestApplySnapshotRejectsUnbracketedIPv6IndexerAuthority(t *testing.T) {
	ctx := context.Background()
	st := openTempStore(t)
	const bracketed = "http://[2001:db8::80]"
	idx := domain.IndexerConfig{
		Name: "IPv6 indexer",
		Kind: domain.IndexerKindTorznab,
		Settings: domain.TorznabSettings{
			BaseURL: bracketed,
			APIKey:  "stored-key",
		},
	}
	apply := func() radarrimport.Report {
		t.Helper()
		rep, err := radarrimport.ApplySnapshot(ctx, st, radarrimport.Snapshot{Indexers: []domain.IndexerConfig{idx}}, radarrimport.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	if rep := apply(); rep.Indexers.Created != 1 {
		t.Fatalf("expected seeded indexer, got %+v", rep.Indexers)
	}
	idx.Priority = 50
	idx.Settings = domain.TorznabSettings{BaseURL: "http://[2001:DB8::80]:80", APIKey: "********"}
	if rep := apply(); rep.Indexers.Updated != 1 {
		t.Fatalf("expected update with equivalent bracketed IPv6 authority, got %+v", rep.Indexers)
	}
	idx.Settings = domain.TorznabSettings{BaseURL: "http://2001:db8::80", APIKey: "********"}
	if rep := apply(); rep.Indexers.Skipped != 1 || rep.Indexers.Updated != 0 {
		t.Fatalf("expected ambiguous authority to prevent the update, got %+v", rep.Indexers)
	}
}

func TestApplySnapshotPreservesDownloadPasswordAtEquivalentEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name    string
		oldHost string
		newHost string
		oldBase string
		newBase string
	}{
		{"URL with embedded zero port", "http://download.example:0", "http://download.example", "/transmission", "/transmission"},
		{"hostname with embedded zero port", "download.example:0", "download.example", "/transmission", "/transmission"},
		{"equivalent Transmission RPC paths", "download.example", "download.example", "/transmission", "/transmission/rpc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := openTempStore(t)
			const storedPassword = "stored-password"
			settings := domain.TransmissionSettings{
				Host: tc.oldHost, URLBase: tc.oldBase, Username: "operator", Password: storedPassword, Category: "before",
			}
			apply := func() radarrimport.Report {
				t.Helper()
				snap := radarrimport.Snapshot{DownloadClients: []domain.DownloadClientConfig{{
					Name: "Transmission", Kind: domain.DownloadClientKindTransmission, Settings: settings,
				}}}
				rep, err := radarrimport.ApplySnapshot(ctx, st, snap, radarrimport.Options{})
				if err != nil {
					t.Fatal(err)
				}
				return rep
			}
			if rep := apply(); rep.DownloadClients.Created != 1 {
				t.Fatalf("expected seeded client, got %+v", rep.DownloadClients)
			}
			settings.Host = tc.newHost
			settings.URLBase = tc.newBase
			settings.Password = "********"
			settings.Category = "after"
			if rep := apply(); rep.DownloadClients.Updated != 1 || rep.DownloadClients.Skipped != 0 {
				t.Fatalf("expected equivalent endpoint update, got %+v", rep.DownloadClients)
			}
			rows, err := st.ReadQueries().ListDownloadClients(ctx)
			if err != nil || len(rows) != 1 {
				t.Fatalf("download clients = %d, err=%v", len(rows), err)
			}
			var saved domain.TransmissionSettings
			if err := json.Unmarshal([]byte(rows[0].SettingsJson), &saved); err != nil {
				t.Fatal(err)
			}
			if saved.Category != "after" || saved.Password != storedPassword {
				t.Fatalf("expected changed category with stored password, got category %q", saved.Category)
			}
		})
	}
}

func TestApplySnapshotReplacesUnreadableIndexerSettingsWithFreshKey(t *testing.T) {
	ctx := context.Background()
	st := openTempStore(t)
	const freshKey = "fresh-test-key"
	var snap radarrimport.Snapshot
	for _, settings := range []domain.IndexerSettings{
		domain.TorznabSettings{BaseURL: "https://torznab.example", APIKey: freshKey, Categories: []int{2000}},
		domain.NewznabSettings{BaseURL: "https://newznab.example", APIKey: freshKey, Categories: []int{2000}},
	} {
		kind := settings.IndexerKind()
		name := string(kind)
		if _, err := st.WriteQueries().CreateIndexer(ctx, sqlc.CreateIndexerParams{
			Name: name, Kind: string(kind), TagsJson: `[]`,
			SettingsJson: `{"baseUrl":"https://old.example","apiKey":"old-test-key","categories":"2000"}`,
		}); err != nil {
			t.Fatal(err)
		}
		snap.Indexers = append(snap.Indexers, domain.IndexerConfig{Name: name, Kind: kind, Settings: settings})
	}
	rep, err := radarrimport.ApplySnapshot(ctx, st, snap, radarrimport.Options{})
	if err != nil || rep.Indexers.Updated != len(snap.Indexers) {
		t.Fatalf("expected both indexers updated, got %+v, err=%v", rep.Indexers, err)
	}
	rows, err := st.ReadQueries().ListIndexers(ctx)
	if err != nil || len(rows) != len(snap.Indexers) {
		t.Fatalf("list indexers: count=%d err=%v", len(rows), err)
	}
	for _, row := range rows {
		var settings struct {
			APIKey     string `json:"apiKey"`
			Categories []int  `json:"categories"`
		}
		if err := json.Unmarshal([]byte(row.SettingsJson), &settings); err != nil || settings.APIKey != freshKey || len(settings.Categories) != 1 || settings.Categories[0] != 2000 {
			t.Fatalf("%s did not store replacement settings: %v", row.Name, err)
		}
	}
}

func TestApplySnapshotKeepsUnreadableDownloadSettingsWithMaskedPassword(t *testing.T) {
	ctx := context.Background()
	st := openTempStore(t)
	seeded, err := st.WriteQueries().CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Name: "Transmission", Kind: string(domain.DownloadClientKindTransmission), TagsJson: `[]`,
		SettingsJson: `{"host":"download.example","port":"9091","password":"stored-test-password"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	settings := domain.TransmissionSettings{Host: "download.example", Port: 9091, Password: "********"}
	snap := radarrimport.Snapshot{DownloadClients: []domain.DownloadClientConfig{{
		Name: seeded.Name, Kind: domain.DownloadClientKindTransmission, Settings: settings, Priority: 25,
	}}}
	rep, err := radarrimport.ApplySnapshot(ctx, st, snap, radarrimport.Options{})
	if err != nil || rep.DownloadClients.Skipped != 1 || rep.DownloadClients.Updated != 0 || len(rep.Warnings) == 0 {
		t.Fatalf("expected masked update skipped with a warning, got %+v, err=%v", rep.DownloadClients, err)
	}
	if got, err := st.ReadQueries().GetDownloadClient(ctx, seeded.ID); err != nil || got != seeded {
		t.Fatalf("masked update did not leave the stored row intact: %v", err)
	}

	settings.Password = "replacement-test-password"
	snap.DownloadClients[0].Settings = settings
	rep, err = radarrimport.ApplySnapshot(ctx, st, snap, radarrimport.Options{})
	if err != nil || rep.DownloadClients.Updated != 1 || rep.DownloadClients.Skipped != 0 {
		t.Fatalf("expected unmasked replacement, got %+v, err=%v", rep.DownloadClients, err)
	}
	got, err := st.ReadQueries().GetDownloadClient(ctx, seeded.ID)
	if err != nil {
		t.Fatal(err)
	}
	var stored domain.TransmissionSettings
	if err := json.Unmarshal([]byte(got.SettingsJson), &stored); err != nil || stored != settings {
		t.Fatalf("did not store the complete replacement settings: %v", err)
	}
}
