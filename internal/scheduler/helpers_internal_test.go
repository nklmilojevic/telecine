package scheduler

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store"
)

func openR10TestStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(dir, "r10.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}
