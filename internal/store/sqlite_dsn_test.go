package store

import (
	"net/url"
	"strings"
	"testing"
)

func TestBuildSQLiteDSNDriveQualified(t *testing.T) {
	const path = "C:/temp/telecine #preview.db"
	for _, readOnly := range []bool{false, true} {
		dsn := buildSQLiteDSN(path, readOnly)
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(dsn, "file:///C:/") || u.Host != "" || u.Path != "/"+path {
			t.Fatalf("readOnly=%t: unexpected SQLite URI %q", readOnly, dsn)
		}
		wantMode := ""
		if readOnly {
			wantMode = "ro"
		}
		if got := u.Query().Get("mode"); got != wantMode {
			t.Fatalf("readOnly=%t: mode = %q, want %q", readOnly, got, wantMode)
		}
	}
}
