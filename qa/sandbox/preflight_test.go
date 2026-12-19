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
	"time"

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
	if err := os.WriteFile(filepath.Join(dataDir, "child-proxy"), []byte(inheritedProxy()), 0o600); err != nil {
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

// inheritedProxy says how the child's environment routes HTTP: the status
// a request off this machine gets through its proxy, and whether loopback
// bypasses it.
func inheritedProxy() string {
	proxy := os.Getenv("HTTPS_PROXY")
	if proxy == "" || os.Getenv("HTTP_PROXY") != proxy {
		return fmt.Sprintf("proxies %q and %q", os.Getenv("HTTP_PROXY"), proxy)
	}
	if !strings.Contains(os.Getenv("NO_PROXY"), "127.0.0.1") {
		return fmt.Sprintf("loopback not bypassed: %q", os.Getenv("NO_PROXY"))
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}, Timeout: 5 * time.Second}
	resp, err := client.Get("http://telecine.invalid/")
	if err != nil {
		return err.Error()
	}
	_ = resp.Body.Close()
	return fmt.Sprint(resp.StatusCode)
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
	// It started offline: its requests off this machine went to the
	// refusing proxy.
	proxied, err := os.ReadFile(filepath.Join(dataDir, "child-proxy"))
	if err != nil || string(proxied) != fmt.Sprint(http.StatusForbidden) {
		t.Fatalf("telecine's request off the machine got %q (%v); want the offline proxy's refusal", proxied, err)
	}
}

// A database another server is serving is left as it is.
func TestTheSandboxLeavesADatabaseAnotherServerServes(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	seedRetainedDatabase(t, dataDir, "log_level: info\n")
	// The lock telecine serve takes.
	lock, err := store.LockServing(filepath.Join(dataDir, "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	err = disableStoredSubtitleProviders(context.Background(), dataDir, noEnv)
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
	if err := disableStoredSubtitleProviders(context.Background(), dataDir, noEnv); err == nil || !strings.Contains(err.Error(), other) {
		t.Fatalf("a config naming %q: %v, want it refused", other, err)
	}
}

// noEnv is an environment with nothing set.
func noEnv(string) (string, bool) { return "", false }

// Preflight leaves the schema to the binary it starts: a retained database
// from before subtitle providers existed gets no migration and no table.
func TestPreflightMigratesNothing(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dataDir, "telecine.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL);
		INSERT INTO schema_migrations VALUES ('001_initial.sql', 't');`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := disableStoredSubtitleProviders(ctx, dataDir, noEnv); err != nil {
		t.Fatalf("preflight on an older schema: %v", err)
	}
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var migrations, tables int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&migrations); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table'`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if migrations != 1 || tables != 1 {
		t.Fatalf("after preflight: %d migrations, %d tables; want the schema as it was", migrations, tables)
	}
}

// Preflight reads the retained config as the child will, with the Sonarr
// port the sandbox gives it: a file whose own Sonarr port is the default
// HTTP port is no conflict once that is overridden.
func TestPreflightReadsTheConfigWithTheChildsSonarrPort(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	seedRetainedDatabase(t, dataDir, fmt.Sprintf("sonarr_port: %d\n", config.Default().Port))
	if err := disableStoredSubtitleProviders(context.Background(), dataDir, noEnv); err == nil {
		t.Fatal("the config's own ports conflict, and the test cannot show the override")
	}
	sup := &TelecineSupervisor{dataDir: dataDir, port: 18080, sonarrPort: 18989}
	env := sup.childEnv("http://127.0.0.1:9")
	if err := disableStoredSubtitleProviders(context.Background(), dataDir, lookupIn(env)); err != nil {
		t.Fatalf("preflight with the child's environment: %v", err)
	}
	if n := enabledProviders(t, dataDir); n != 0 {
		t.Fatalf("%d providers enabled, want none", n)
	}
}

// The child's environment has the sandbox's settings and none inherited.
func TestTheChildEnvironmentIsTheSandboxs(t *testing.T) {
	t.Setenv("TELECINE_SONARR_PORT", "1")
	t.Setenv("TELECINE_DB_PATH", "/elsewhere.db")
	sup := &TelecineSupervisor{port: 18080, sonarrPort: 18989}
	lookup := lookupIn(sup.childEnv("http://127.0.0.1:9"))
	if v, _ := lookup("TELECINE_SONARR_PORT"); v != "18989" {
		t.Errorf("TELECINE_SONARR_PORT = %q, want the allocated port", v)
	}
	if v, ok := lookup("TELECINE_DB_PATH"); ok {
		t.Errorf("TELECINE_DB_PATH = %q inherited", v)
	}
}

// A retained database that is a link to a database outside the data
// directory, another stopped installation's, is refused, not prepared:
// that database keeps its providers.
func TestTheSandboxRefusesADatabaseLinkedFromOutsideItsDataDirectory(t *testing.T) {
	dir := t.TempDir()
	elsewhere := filepath.Join(dir, "elsewhere")
	seedRetainedDatabase(t, elsewhere, "log_level: info\n")
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "config.yaml"), []byte("log_level: info\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(elsewhere, "telecine.db"), filepath.Join(dataDir, "telecine.db")); err != nil {
		t.Fatal(err)
	}
	if err := disableStoredSubtitleProviders(context.Background(), dataDir, noEnv); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("a database linked from outside the data directory: %v, want it refused", err)
	}
	if n := enabledProviders(t, elsewhere); n != 1 {
		t.Fatalf("%d providers enabled, want the other database unchanged", n)
	}
}

// The data directory itself may be a link: its own database is prepared.
func TestTheSandboxPreparesTheDatabaseOfALinkedDataDirectory(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	seedRetainedDatabase(t, real, "log_level: info\n")
	dataDir := filepath.Join(dir, "data")
	if err := os.Symlink(real, dataDir); err != nil {
		t.Fatal(err)
	}
	if err := disableStoredSubtitleProviders(context.Background(), dataDir, noEnv); err != nil {
		t.Fatal(err)
	}
	if n := enabledProviders(t, real); n != 0 {
		t.Fatalf("%d providers enabled, want them off", n)
	}
}

// A retained database that is a hard link to another stopped
// installation's database is that database: it is refused, not prepared,
// and the other database keeps its providers. So is a link inside the
// data directory to such a file.
func TestTheSandboxRefusesAHardLinkedDatabase(t *testing.T) {
	for _, viaSymlink := range []bool{false, true} {
		t.Run(fmt.Sprintf("via symlink %v", viaSymlink), func(t *testing.T) {
			dir := t.TempDir()
			elsewhere := filepath.Join(dir, "elsewhere")
			seedRetainedDatabase(t, elsewhere, "log_level: info\n")
			dataDir := filepath.Join(dir, "data")
			if err := os.MkdirAll(dataDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dataDir, "config.yaml"), []byte("log_level: info\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			linked := filepath.Join(dataDir, "telecine.db")
			if viaSymlink {
				linked = filepath.Join(dataDir, "kept.db")
				if err := os.Symlink("kept.db", filepath.Join(dataDir, "telecine.db")); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Link(filepath.Join(elsewhere, "telecine.db"), linked); err != nil {
				t.Fatal(err)
			}
			if err := disableStoredSubtitleProviders(context.Background(), dataDir, noEnv); err == nil || !strings.Contains(err.Error(), "hard link") {
				t.Fatalf("a hard-linked database: %v, want it refused", err)
			}
			if n := enabledProviders(t, elsewhere); n != 1 {
				t.Fatalf("%d providers enabled, want the other database unchanged", n)
			}
		})
	}
}
