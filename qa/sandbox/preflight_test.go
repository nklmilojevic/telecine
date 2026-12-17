package main

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/store"
)

// fakeTelecineEnv makes the test binary act as telecine serve: it records
// how many subtitle providers the database had enabled when it started,
// initialises its config as serve does, then answers /ping until stopped.
const fakeTelecineEnv = "QA_SANDBOX_FAKE_TELECINE"

func TestMain(m *testing.M) {
	if os.Getenv(fakeTelecineEnv) == "1" {
		os.Exit(fakeTelecine(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeTelecine(args []string) int {
	var dataDir, port string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--data-dir":
			dataDir = args[i+1]
		case "--port":
			port = args[i+1]
		}
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "telecine.db")+"?mode=ro")
	if err != nil {
		return 2
	}
	var enabled int
	err = db.QueryRow(`SELECT COUNT(*) FROM subtitle_providers WHERE enabled <> 0`).Scan(&enabled)
	_ = db.Close()
	if err != nil {
		return 3
	}
	if err := os.WriteFile(filepath.Join(dataDir, "child-saw"), []byte(fmt.Sprint(enabled)), 0o600); err != nil {
		return 4
	}
	if _, err := config.Load(filepath.Join(dataDir, "config.yaml")); err != nil {
		return 5
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return 6
	}
	_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	return 0
}

// seedRetainedDatabase leaves in dataDir what an earlier run would: a
// config and a database with an enabled subtitle provider.
func seedRetainedDatabase(t *testing.T, dataDir, configYAML string) {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "config.yaml"), []byte(configYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(dataDir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `INSERT INTO subtitle_providers (kind, name, enabled, priority, settings_json)
		VALUES ('tvsubtitles', 'TVSubtitles', 1, 3, '{}')`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

func enabledProviders(t *testing.T, dataDir string) int {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(dataDir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	var n int
	if err := st.ReaderDB().QueryRow(`SELECT COUNT(*) FROM subtitle_providers WHERE enabled <> 0`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Start turns the retained providers off before the child opens the
// database: the child's first read already sees them off.
func TestStartDisablesProvidersBeforeTelecineRuns(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	seedRetainedDatabase(t, dataDir, "log_level: info\n")
	t.Setenv(fakeTelecineEnv, "1")
	sup, err := NewTelecineSupervisor(SupervisorConfig{
		BinPath: os.Args[0], DataDir: dataDir, LogPath: filepath.Join(dir, "telecine.log"),
		TMDBURL: "http://127.0.0.1:1", SkyHookURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sup.Stop() })
	saw, err := os.ReadFile(filepath.Join(dataDir, "child-saw"))
	if err != nil || string(saw) != "0" {
		t.Fatalf("telecine started with %q providers enabled (%v); want none", saw, err)
	}
}

// A database another server is serving is left as it is.
func TestTheSandboxLeavesADatabaseAnotherServerServes(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	seedRetainedDatabase(t, dataDir, "log_level: info\n")
	lock, err := lockServing(filepath.Join(dataDir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	err = disableStoredSubtitleProviders(context.Background(), dataDir)
	_ = lock.Close()
	if err == nil || !strings.Contains(err.Error(), "another telecine is serving") {
		t.Fatalf("preparing a served database: %v, want it refused", err)
	}
	if n := enabledProviders(t, dataDir); n != 1 {
		t.Fatalf("%d providers enabled, want the served database unchanged", n)
	}
}

// A retained config naming another database is refused, not prepared in
// the wrong file.
func TestTheSandboxRefusesAConfigNamingAnotherDatabase(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	other := filepath.Join(dir, "elsewhere.db")
	seedRetainedDatabase(t, dataDir, "db_path: "+other+"\n")
	if err := disableStoredSubtitleProviders(context.Background(), dataDir); err == nil || !strings.Contains(err.Error(), other) {
		t.Fatalf("a config naming %q: %v, want it refused", other, err)
	}
}
