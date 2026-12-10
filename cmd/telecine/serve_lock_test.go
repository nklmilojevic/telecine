package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
)

func TestRunServeRefusesLockedDatabaseBeforeOpeningStore(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.DBPath = filepath.Join(dir, "telecine.db")
	cfg.APIKey = "serving-lock-test-key"
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	lock, err := lockServingDatabase(cfg.DBPath)
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip("platform does not support the database serving lock")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	opts := serveOptions{configPath: cfgPath, configSet: true}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // A broken lock must not leave this test serving indefinitely.
	err = runServe(ctx, opts, io.Discard, func(string) (string, bool) { return "", false })
	if err == nil || !strings.Contains(err.Error(), "acquire serving lock") {
		t.Fatalf("serve with locked database: %v, want lock refusal before opening store", err)
	}
	if _, err := os.Stat(cfg.DBPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second serve touched database: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := lockServingDatabase(cfg.DBPath)
	if err != nil {
		t.Fatalf("acquire after server released the lock: %v", err)
	}
	_ = reopened.Close()
}
