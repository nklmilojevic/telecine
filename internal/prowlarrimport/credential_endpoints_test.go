package prowlarrimport_test

import (
	"context"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/prowlarrimport"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestApplySnapshotBindsProwlarrMaskedCredentials(t *testing.T) {
	ctx := context.Background()
	st, _ := openTempStore(t)
	const storedKey = "stored-indexer-key"
	const proxyPassword = "stored-proxy-password"
	const clientPassword = "stored-client-password"
	idx := domain.NewznabSettings{BaseURL: "https://indexer.example", APIKey: storedKey}
	proxy := domain.IndexerProxyConfig{Name: "Proxy", Kind: domain.IndexerProxyKindHTTP, Host: "proxy.example", Port: 8080, Username: "proxy-user", Password: proxyPassword}
	dc := domain.QBittorrentSettings{Host: "download.example", Username: "download-user", Password: clientPassword}
	snap := prowlarrimport.Snapshot{
		Indexers:        []domain.IndexerConfig{{Name: "Indexer", Kind: domain.IndexerKindNewznab, Settings: idx}},
		IndexerProxies:  []domain.IndexerProxyConfig{proxy},
		DownloadClients: []domain.DownloadClientConfig{{Name: "Client", Kind: domain.DownloadClientKindQBittorrent, Settings: dc}},
	}
	apply := func(t *testing.T, dryRun bool) *prowlarrimport.Report {
		t.Helper()
		rep, err := prowlarrimport.ApplySnapshot(ctx, st, snap, prowlarrimport.Options{DryRun: dryRun})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	read := func(t *testing.T) (sqlc.Indexer, sqlc.IndexerProxy, sqlc.DownloadClient) {
		t.Helper()
		q := st.ReadQueries()
		ix, err := q.ListIndexers(ctx)
		if err != nil || len(ix) != 1 {
			t.Fatalf("expected one indexer, got %d, err=%v", len(ix), err)
		}
		px, err := q.ListIndexerProxies(ctx)
		if err != nil || len(px) != 1 {
			t.Fatalf("expected one proxy, got %d, err=%v", len(px), err)
		}
		clients, err := q.ListDownloadClients(ctx)
		if err != nil || len(clients) != 1 {
			t.Fatalf("expected one client, got %d, err=%v", len(clients), err)
		}
		return ix[0], px[0], clients[0]
	}
	apply(t, false)
	beforeIndex, beforeProxy, beforeClient := read(t)
	snap.Indexers[0].Priority = 30
	snap.DownloadClients[0].Priority = 30
	snap.MaskedSecretFields = []prowlarrimport.MaskedCredentialProvider{
		{Kind: "indexer", Name: "Indexer", MaskedFields: []string{"apiKey"}},
		{Kind: "indexer_proxy", Name: "Proxy", MaskedFields: []string{"password"}},
		{Kind: "download_client", Name: "Client", MaskedFields: []string{"password"}},
	}
	for _, tc := range []struct {
		name, proxyHost, proxyUser, clientHost, clientUser string
	}{
		{"different endpoints", "other-proxy.example", proxy.Username, "other-download.example", dc.Username},
		{"different accounts", proxy.Host, "new-proxy-user", dc.Host, "new-download-user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap.Indexers[0].Settings = domain.NewznabSettings{BaseURL: idx.BaseURL, APIPath: "/other-api"}
			snap.IndexerProxies[0] = domain.IndexerProxyConfig{Name: proxy.Name, Kind: proxy.Kind, Port: proxy.Port, Host: tc.proxyHost, Username: tc.proxyUser}
			snap.DownloadClients[0].Settings = domain.QBittorrentSettings{Host: tc.clientHost, Username: tc.clientUser}
			for _, dryRun := range []bool{true, false} {
				rep := apply(t, dryRun)
				if rep.Counts.Indexers.Skipped != 1 || rep.Counts.IndexerProxies.Skipped != 1 || rep.Counts.DownloadClients.Skipped != 1 ||
					!strings.Contains(strings.Join(rep.Warnings, "\n"), "cannot be bound") {
					t.Fatalf("dryRun=%t: expected warnings and all updates skipped, got %+v", dryRun, rep.Counts)
				}
			}
			gotIndex, gotProxy, gotClient := read(t)
			if gotIndex != beforeIndex || gotProxy != beforeProxy || gotClient != beforeClient {
				t.Fatal("conflicting update changed a stored provider")
			}
		})
	}

	snap.Indexers[0].Settings = domain.NewznabSettings{BaseURL: idx.BaseURL, APIPath: "/api"}
	proxy.Host = "PROXY.example"
	proxy.Password = ""
	proxy.RequestTimeout = 30
	snap.IndexerProxies[0] = proxy
	snap.DownloadClients[0].Settings = domain.QBittorrentSettings{Host: "DOWNLOAD.example", Username: dc.Username}
	if rep := apply(t, false); rep.Counts.Indexers.Updated != 1 || rep.Counts.IndexerProxies.Updated != 1 || rep.Counts.DownloadClients.Updated != 1 {
		t.Fatalf("expected equivalent endpoints to update all providers, got %+v", rep.Counts)
	}
	gotIndex, gotProxy, gotClient := read(t)
	if !strings.Contains(gotIndex.SettingsJson, storedKey) || !strings.Contains(gotProxy.SettingsJson, proxyPassword) ||
		!strings.Contains(gotClient.SettingsJson, clientPassword) {
		t.Fatal("equivalent endpoint update did not preserve stored credentials")
	}
}

func TestApplySnapshotBindsProwlarrMaskedWebhookPassword(t *testing.T) {
	ctx := context.Background()
	st, _ := openTempStore(t)
	const password = "stored-webhook-password"
	webhook := domain.WebhookSettings{URL: "https://notify.example/hooks", Username: "operator", Password: password}
	snap := prowlarrimport.Snapshot{
		Notifications: []domain.NotificationConfig{{Name: "Webhook", Kind: domain.NotificationKindWebhook, Settings: webhook}},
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
	snap.MaskedSecretFields = []prowlarrimport.MaskedCredentialProvider{{Kind: "notification", Name: "Webhook", MaskedFields: []string{"password"}}}
	webhook.Password = ""
	webhook.URL = "https://NOTIFY.example:443/hooks"
	snap.Notifications[0].Settings = webhook
	snap.Notifications[0].Enabled = true
	if rep := apply(false); rep.Counts.Notifications.Updated != 1 {
		t.Fatalf("expected the same-endpoint update, got %+v", rep.Counts.Notifications)
	}

	webhook.Username = "another-operator"
	snap.Notifications[0].Settings = webhook
	for _, dryRun := range []bool{true, false} {
		if rep := apply(dryRun); rep.Counts.Notifications.Skipped != 1 {
			t.Fatalf("dryRun=%t: expected account change to be skipped, got %+v", dryRun, rep.Counts.Notifications)
		}
	}
	rows, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected one notification, got %d, err=%v", len(rows), err)
	}
	settings, err := domain.UnmarshalNotificationSettings(domain.NotificationKindWebhook, []byte(rows[0].SettingsJson))
	got, ok := settings.(domain.WebhookSettings)
	if err != nil || !ok || got.Password != password || got.Username != "operator" || rows[0].Enabled != 1 {
		t.Fatalf("expected the updated webhook to keep its account and password, err=%v", err)
	}
}
