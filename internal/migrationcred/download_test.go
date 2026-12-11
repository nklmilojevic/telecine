package migrationcred

import (
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestMergeDownloadClientSecretsPreservesPasswordVerbatim(t *testing.T) {
	for _, password := range []string{" \t ", " padded password "} {
		incoming := domain.TransmissionSettings{Host: "downloads.example", Username: "operator"}
		stored := incoming
		stored.Password = password
		merged, allowed := MergeDownloadClientSecrets(incoming, stored, true, MaskedFields{Password: true, ClearUnavailable: true})
		if merged != stored || !allowed {
			t.Fatal("same-account update did not retain the exact stored password")
		}
	}
}

func TestMergeDownloadClientSecretsRejectsUnverifiedRetention(t *testing.T) {
	stored := domain.TransmissionSettings{Host: "downloads.example", Username: "operator", Password: "stored-fixture-password"}
	for _, tc := range []struct {
		name, host, account string
		stored              domain.DownloadClientSettings
	}{
		{"wrong account", stored.Host, "another-operator", stored},
		{"unreadable settings", stored.Host, stored.Username, nil},
		{"unverifiable endpoint", "", stored.Username, domain.TransmissionSettings{Username: stored.Username, Password: stored.Password}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			incoming := domain.TransmissionSettings{Host: tc.host, Username: tc.account, Password: maskedSecret}
			merged, allowed := MergeDownloadClientSecrets(incoming, tc.stored, true, MaskedFields{})
			if allowed || merged != incoming {
				t.Fatal("unverified masked update received stored credentials")
			}
		})
	}
}
