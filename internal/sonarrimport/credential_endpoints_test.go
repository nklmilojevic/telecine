package sonarrimport_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/sonarrimport"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestApplySnapshotBindsSonarrMaskedCredentials(t *testing.T) {
	ctx := context.Background()
	st, _ := openTempStore(t)
	const storedKey = "stored-indexer-key"
	const storedPassword = "stored-download-password"
	idx := domain.TorznabSettings{BaseURL: "https://indexer.example", APIKey: storedKey}
	dc := domain.TransmissionSettings{Host: "download.example", Username: "operator", Password: storedPassword}
	snap := sonarrimport.Snapshot{
		Tags: []domain.Tag{{ID: 10, Label: "primary"}, {ID: 20, Label: "secondary"}},
		Indexers: []domain.IndexerConfig{{
			Name: "Indexer", Kind: domain.IndexerKindTorznab, Tags: []int64{10}, Settings: idx,
		}},
		DownloadClients: []domain.DownloadClientConfig{{
			Name: "Downloader", Kind: domain.DownloadClientKindTransmission, Settings: dc,
		}},
	}
	apply := func(t *testing.T, dryRun bool) *sonarrimport.Report {
		t.Helper()
		rep, err := sonarrimport.ApplySnapshot(ctx, st, snap, sonarrimport.Options{DryRun: dryRun})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	apply(t, false)
	tags, err := st.ReadQueries().ListTags(ctx)
	if err != nil || len(tags) != 2 {
		t.Fatalf("expected two imported tags, got %d, err=%v", len(tags), err)
	}
	for _, tag := range tags {
		if _, err := st.WriteQueries().CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
			Name: tag.Label, Kind: string(domain.IndexerProxyKindHTTP), SettingsJson: `{"host":"proxy.example","port":8080}`, TagsJson: fmt.Sprintf("[%d]", tag.ID),
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(t *testing.T) (sqlc.Indexer, sqlc.DownloadClient) {
		t.Helper()
		ix, err := st.ReadQueries().ListIndexers(ctx)
		if err != nil || len(ix) != 1 {
			t.Fatalf("expected one indexer, got %d, err=%v", len(ix), err)
		}
		clients, err := st.ReadQueries().ListDownloadClients(ctx)
		if err != nil || len(clients) != 1 {
			t.Fatalf("expected one download client, got %d, err=%v", len(clients), err)
		}
		return ix[0], clients[0]
	}
	beforeIndex, beforeClient := read(t)
	snap.Indexers[0].Priority = 30
	snap.DownloadClients[0].Priority = 30
	snap.MaskedSecretFields = []sonarrimport.MaskedCredentialProvider{
		{Kind: "indexer", Name: "Indexer", MaskedFields: []string{"apiKey"}},
		{Kind: "download_client", Name: "Downloader", MaskedFields: []string{"password"}},
	}
	for _, tc := range []struct {
		name, baseURL, host, username string
		tag                           int64
	}{
		{"different endpoints", "https://other-indexer.example", "other-download.example", "operator", 10},
		{"different proxy and account", idx.BaseURL, dc.Host, "other-operator", 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap.Indexers[0].Tags = []int64{tc.tag}
			snap.Indexers[0].Settings = domain.TorznabSettings{BaseURL: tc.baseURL}
			snap.DownloadClients[0].Settings = domain.TransmissionSettings{Host: tc.host, Username: tc.username}
			for _, dryRun := range []bool{true, false} {
				rep := apply(t, dryRun)
				if rep.Counts.Indexers.Skipped != 1 || rep.Counts.DownloadClients.Skipped != 1 ||
					!strings.Contains(strings.Join(rep.Warnings, "\n"), "cannot be bound") {
					t.Fatalf("dryRun=%t: expected warning and both updates skipped, got %+v", dryRun, rep.Counts)
				}
			}
			gotIndex, gotClient := read(t)
			if gotIndex != beforeIndex || gotClient != beforeClient {
				t.Fatal("conflicting update changed a stored provider")
			}
		})
	}

	snap.Indexers[0].Tags = []int64{10}
	snap.Indexers[0].Settings = domain.TorznabSettings{BaseURL: "https://INDEXER.example:443"}
	snap.DownloadClients[0].Settings = domain.TransmissionSettings{Host: "DOWNLOAD.example", Username: dc.Username}
	if rep := apply(t, false); rep.Counts.Indexers.Updated != 1 || rep.Counts.DownloadClients.Updated != 1 {
		t.Fatalf("expected equivalent endpoints to update both providers, got %+v", rep.Counts)
	}
	gotIndex, gotClient := read(t)
	if !strings.Contains(gotIndex.SettingsJson, storedKey) || !strings.Contains(gotClient.SettingsJson, storedPassword) {
		t.Fatal("equivalent endpoint update did not preserve stored credentials")
	}
}

func TestApplySnapshotBindsSonarrSuffixedWebhookPassword(t *testing.T) {
	ctx := context.Background()
	st, _ := openTempStore(t)
	const password = "stored-webhook-password"
	const endpoint = "https://notify.example/series"
	webhook := domain.WebhookSettings{URL: "https://notify.example/movies", Username: "operator", Password: password}
	snap := sonarrimport.Snapshot{
		Notifications: []domain.NotificationConfig{{Name: "Webhook", Kind: domain.NotificationKindWebhook, Settings: webhook, MediaScope: domain.MediaTypeMovie}},
	}
	apply := func(dryRun bool) *sonarrimport.Report {
		t.Helper()
		rep, err := sonarrimport.ApplySnapshot(ctx, st, snap, sonarrimport.Options{DryRun: dryRun})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	apply(false)
	webhook.URL = endpoint
	snap.Notifications[0].Settings = webhook
	snap.Notifications[0].MediaScope = domain.MediaTypeSeries
	if rep := apply(false); rep.Counts.Notifications.Created != 1 {
		t.Fatalf("expected the series notification to be disambiguated, got %+v", rep.Counts.Notifications)
	}

	snap.MaskedSecretFields = []sonarrimport.MaskedCredentialProvider{{Kind: "notification", Name: "Webhook", MaskedFields: []string{"password"}}}
	webhook.Password = ""
	snap.Notifications[0].Settings = webhook
	snap.Notifications[0].Enabled = true
	if rep := apply(false); rep.Counts.Notifications.Updated != 1 {
		t.Fatalf("expected the same-endpoint update, got %+v", rep.Counts.Notifications)
	}

	webhook.URL = "https://notify.example/new-series"
	snap.Notifications[0].Settings = webhook
	for _, dryRun := range []bool{true, false} {
		if rep := apply(dryRun); rep.Counts.Notifications.Skipped != 1 {
			t.Fatalf("dryRun=%t: expected endpoint change to be skipped, got %+v", dryRun, rep.Counts.Notifications)
		}
	}
	rows, err := st.ReadQueries().ListNotifications(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("expected two notifications, got %d, err=%v", len(rows), err)
	}
	for _, row := range rows {
		if row.Name != "Webhook (Sonarr)" {
			continue
		}
		settings, err := domain.UnmarshalNotificationSettings(domain.NotificationKindWebhook, []byte(row.SettingsJson))
		got, ok := settings.(domain.WebhookSettings)
		if err != nil || !ok || got.URL != endpoint || got.Password != password || row.Enabled != 1 {
			t.Fatalf("expected the updated series webhook to keep its endpoint and password, err=%v", err)
		}
		return
	}
	t.Fatal("expected the suffixed Sonarr webhook")
}

func TestRunSonarrPreviewDoesNotRetainRequestKey(t *testing.T) {
	const requestKey = "sonarr-preview-request-key"
	const serverSecret = "configured-server-secret"
	redactor := config.NewRedactor(serverSecret)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, r.Header.Get("X-Api-Key")+" "+serverSecret, http.StatusUnauthorized)
	}))
	defer srv.Close()

	_, err := sonarrimport.Run(context.Background(), sonarrimport.Options{
		FromURL: srv.URL, FromAPIKey: requestKey, Redactor: redactor, HTTPClient: srv.Client(), DryRun: true,
	})
	if err == nil || strings.Contains(err.Error(), requestKey) || strings.Contains(err.Error(), serverSecret) {
		t.Fatal("preview must fail without returning credentials")
	}
	if redactor.RedactString(requestKey) != requestKey || redactor.RedactString(serverSecret) == serverSecret {
		t.Fatal("preview changed the shared redactor")
	}
}
