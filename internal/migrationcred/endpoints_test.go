package migrationcred

import "testing"

func TestCanonicalURLHost(t *testing.T) {
	for _, tc := range []struct{ host, want string }{
		{"INDEXER.example:80", "indexer.example"},
		{"BÜCHER.example", "bÜcher.example"},
		{"[2001:DB8::1]:80", "[2001:db8::1]"},
		{"[FE80::1%Eth0]", "[fe80::1%Eth0]"},
		{"2001:db8::1", ""},
	} {
		t.Run(tc.host, func(t *testing.T) {
			if got := CanonicalURLHost("http", tc.host); got != tc.want {
				t.Fatalf("authority = %q, want %q", got, tc.want)
			}
		})
	}
}
