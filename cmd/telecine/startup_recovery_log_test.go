package main

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store"
)

// A recovery that fails still logs the settings it could not read: the
// fatal error does not carry them.
func TestStartupRecoveryLogsSettingErrorsWhenItFails(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	if err := recoverAtStartup(ctx, t.TempDir(), importer.New(st, nil, nil, importer.DefaultConfig()), logger); err == nil {
		t.Fatal("startup recovery with its settings unreadable succeeded")
	}
	for _, want := range []string{"failed to read the recycle bin setting", "failed to list root folders"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("logs = %q; want %q", logs.String(), want)
		}
	}
}
