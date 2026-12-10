package v3

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

type cancelingManualImportProber struct {
	cancel context.CancelFunc
}

func (p cancelingManualImportProber) Probe(context.Context, string) (*domain.MediaInfo, error) {
	p.cancel()
	return nil, errors.New("probe interrupted")
}

func TestScanManualImportFilesDoesNotFallBackAfterCancellation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "example.mkv"), []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := &Server{prober: cancelingManualImportProber{cancel: cancel}, nowFn: time.Now}
	if got, err := srv.scanManualImportFiles(ctx, dir, dir, 0); !errors.Is(err, context.Canceled) || len(got) != 0 {
		t.Fatalf("manual import after canceled probe: %v, %v", got, err)
	}
	if got, err := scanManualImportFilesFallback(ctx, dir, dir); !errors.Is(err, context.Canceled) || len(got) != 0 {
		t.Fatalf("fallback with canceled context: %v, %v", got, err)
	}
}
