package migrationcred

import (
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestMergeNotificationSecretsIgnoresInactiveAppriseStatelessURLs(t *testing.T) {
	stored := `{"serverUrl":"https://apprise.example","configurationKey":"team","statelessUrls":"old-url","authUsername":"alice","authPassword":"stored-password"}`
	incoming := domain.AppriseSettings{
		ServerURL: "https://apprise.example", ConfigurationKey: "team", StatelessURLs: "new-url",
		AuthUsername: "alice", AuthPassword: "********",
	}
	merged, conflict := MergeNotificationSecrets(incoming, &stored, func(string) bool { return true }, false)
	got, ok := merged.(domain.AppriseSettings)
	if conflict != "" || !ok || got.AuthPassword != "stored-password" || got.StatelessURLs != incoming.StatelessURLs {
		t.Fatalf("keyed Apprise update did not preserve the saved password, conflict=%q", conflict)
	}
}

func TestMergeNotificationSecretsReportsUnreadableStoredSettings(t *testing.T) {
	stored := `not JSON`
	settings := domain.PlexSettings{Host: "plex.example", AuthToken: "********"}
	_, conflict := MergeNotificationSecrets(settings, &stored, func(string) bool { return true }, false)
	if conflict != "stored notification settings are unreadable" {
		t.Fatalf("unexpected conflict %q", conflict)
	}
}
