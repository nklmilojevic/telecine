package download

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
)

func parseServerHostPort(t *testing.T, serverURL string) (string, int) {
	t.Helper()
	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatalf("parse test server url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host port %q: %v", u.Host, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse port %q: %v", portStr, err)
	}
	return host, port
}

func TestNewClientFactory(t *testing.T) {
	tmpDir := t.TempDir()

	cases := []struct {
		name     string
		cfg      domain.DownloadClientConfig
		wantProt domain.Protocol
	}{
		{
			name: "qbittorrent value",
			cfg: domain.DownloadClientConfig{
				Kind:     domain.DownloadClientKindQBittorrent,
				Name:     "qBit",
				Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080},
			},
			wantProt: domain.ProtocolTorrent,
		},
		{
			name: "qbittorrent pointer",
			cfg: domain.DownloadClientConfig{
				Kind:     domain.DownloadClientKindQBittorrent,
				Name:     "qBitPtr",
				Settings: &domain.QBittorrentSettings{Host: "localhost", Port: 8080},
			},
			wantProt: domain.ProtocolTorrent,
		},
		{
			name: "transmission",
			cfg: domain.DownloadClientConfig{
				Kind:     domain.DownloadClientKindTransmission,
				Name:     "Trans",
				Settings: domain.TransmissionSettings{Host: "localhost", Port: 9091, URLBase: "/transmission/"},
			},
			wantProt: domain.ProtocolTorrent,
		},
		{
			name: "sabnzbd",
			cfg: domain.DownloadClientConfig{
				Kind:     domain.DownloadClientKindSABnzbd,
				Name:     "SAB",
				Settings: domain.SABnzbdSettings{Host: "localhost", Port: 8080, APIKey: "secret"},
			},
			wantProt: domain.ProtocolUsenet,
		},
		{
			name: "nzbget",
			cfg: domain.DownloadClientConfig{
				Kind:     domain.DownloadClientKindNZBGet,
				Name:     "NZBGet",
				Settings: domain.NZBGetSettings{Host: "localhost", Port: 6789},
			},
			wantProt: domain.ProtocolUsenet,
		},
		{
			name: "blackhole",
			cfg: domain.DownloadClientConfig{
				Kind:     domain.DownloadClientKindBlackhole,
				Name:     "Blackhole",
				Settings: domain.BlackholeSettings{Protocol: domain.ProtocolTorrent, Folder: tmpDir},
			},
			wantProt: domain.ProtocolTorrent,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, err := NewClient(tc.cfg)
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			if client.Protocol() != tc.wantProt {
				t.Fatalf("Protocol() = %q, want %q", client.Protocol(), tc.wantProt)
			}
			if client.Config().Name != tc.cfg.Name {
				t.Fatalf("Config().Name = %q, want %q", client.Config().Name, tc.cfg.Name)
			}
		})
	}
}

func TestNewClientValidationErrors(t *testing.T) {
	badConfigs := []domain.DownloadClientConfig{
		{Kind: "unknown"},
		{Kind: domain.DownloadClientKindQBittorrent, Name: "missing"},
		{
			Kind:     domain.DownloadClientKindQBittorrent,
			Settings: domain.TransmissionSettings{Host: "localhost", Port: 9091},
		},
		{
			Kind:     domain.DownloadClientKindQBittorrent,
			Settings: (*domain.QBittorrentSettings)(nil),
		},
		{
			Kind:     domain.DownloadClientKindSABnzbd,
			Settings: domain.SABnzbdSettings{Host: "", Port: 8080},
		},
		{
			Kind:     domain.DownloadClientKindNZBGet,
			Settings: domain.NZBGetSettings{Host: "localhost", Port: 70000},
		},
		{
			Kind:     domain.DownloadClientKindBlackhole,
			Settings: domain.BlackholeSettings{Protocol: domain.ProtocolUnknown, Folder: t.TempDir()},
		},
		{
			Kind:     domain.DownloadClientKindBlackhole,
			Settings: domain.BlackholeSettings{Protocol: domain.ProtocolTorrent, Folder: ""},
		},
	}

	for i, cfg := range badConfigs {
		if _, err := NewClient(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("case %d: NewClient() err = %v, want ErrInvalidConfig", i, err)
		}
	}
}

func TestSecretRedactionAcrossClients(t *testing.T) {
	const (
		secretPass   = "super-secret-pass-98765"
		secretAPIKey = "sab-secret-api-key-12345"
		secretExtra  = "custom-bearer-extra-xyz"
		secretSID    = "qbit-secret-session-cookie"
	)

	t.Run("qbittorrent redacts password, cookie, and custom secret", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "login failed for password="+secretPass+" SID="+secretSID+" token="+secretExtra, http.StatusInternalServerError)
		}))
		defer srv.Close()

		host, port := parseServerHostPort(t, srv.URL)
		client, err := NewClient(domain.DownloadClientConfig{
			Kind: domain.DownloadClientKindQBittorrent,
			Name: "qBit",
			Settings: domain.QBittorrentSettings{
				Host:     host,
				Port:     port,
				Username: "admin",
				Password: secretPass,
				APIKey:   secretAPIKey,
			},
		}, WithRedactor(config.NewRedactor(secretExtra)))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		_, err = client.Test(context.Background())
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		assertNoSecrets(t, err.Error(), secretPass, secretAPIKey, secretExtra, secretSID)
	})

	t.Run("sabnzbd redacts apikey from query url and body errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "bad apikey="+secretAPIKey+" Authorization: Basic dXNlcjpwYXNz", http.StatusBadRequest)
		}))
		host, port := parseServerHostPort(t, srv.URL)
		// Close immediately to also test *url.Error redaction with apikey in query string.
		srv.Close()

		client, err := NewClient(domain.DownloadClientConfig{
			Kind: domain.DownloadClientKindSABnzbd,
			Name: "SAB",
			Settings: domain.SABnzbdSettings{
				Host:     host,
				Port:     port,
				APIKey:   secretAPIKey,
				Password: secretPass,
			},
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		_, err = client.Test(context.Background())
		if err == nil {
			t.Fatal("expected connection error, got nil")
		}
		assertNoSecrets(t, err.Error(), secretAPIKey, secretPass)

		// Also verify HTTP error body redaction when server responds.
		srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "upstream rejected apikey="+secretAPIKey+" Basic YWJjZGVm", http.StatusBadRequest)
		}))
		defer srv2.Close()

		host2, port2 := parseServerHostPort(t, srv2.URL)
		client2, err := NewClient(domain.DownloadClientConfig{
			Kind: domain.DownloadClientKindSABnzbd,
			Name: "SAB2",
			Settings: domain.SABnzbdSettings{
				Host:   host2,
				Port:   port2,
				APIKey: secretAPIKey,
			},
		})
		if err != nil {
			t.Fatalf("NewClient2: %v", err)
		}

		_, err = client2.GetItems(context.Background())
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		assertNoSecrets(t, err.Error(), secretAPIKey, "YWJjZGVm")
	})

	t.Run("transmission and nzbget redact passwords and basic auth", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "auth error for "+secretPass+" Authorization: Basic c2VjcmV0", http.StatusBadGateway)
		}))
		defer srv.Close()

		host, port := parseServerHostPort(t, srv.URL)

		transClient, err := NewClient(domain.DownloadClientConfig{
			Kind: domain.DownloadClientKindTransmission,
			Name: "Trans",
			Settings: domain.TransmissionSettings{
				Host:     host,
				Port:     port,
				Username: "rpc",
				Password: secretPass,
			},
		})
		if err != nil {
			t.Fatalf("NewClient transmission: %v", err)
		}
		if _, err := transClient.Test(context.Background()); err == nil {
			t.Fatal("expected error from transmission")
		} else {
			assertNoSecrets(t, err.Error(), secretPass, "c2VjcmV0")
		}

		nzbClient, err := NewClient(domain.DownloadClientConfig{
			Kind: domain.DownloadClientKindNZBGet,
			Name: "NZBGet",
			Settings: domain.NZBGetSettings{
				Host:     host,
				Port:     port,
				Username: "nzbget",
				Password: secretPass,
			},
		})
		if err != nil {
			t.Fatalf("NewClient nzbget: %v", err)
		}
		if _, err := nzbClient.Test(context.Background()); err == nil {
			t.Fatal("expected error from nzbget")
		} else {
			assertNoSecrets(t, err.Error(), secretPass, "c2VjcmV0")
		}
	})
}

func assertNoSecrets(t *testing.T, msg string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(msg, s) {
			t.Fatalf("error message %q leaked secret %q", msg, s)
		}
	}
}
