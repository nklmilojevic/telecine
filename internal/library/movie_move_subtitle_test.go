package library_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/fsjournal/hookfs"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

// A subtitle downloaded while a cross-device move copies the movie's
// folder waits for the move and lands beside the moved video only.
func TestASubtitleDownloadDuringACrossDeviceMoveLandsAtTheDestination(t *testing.T) {
	var (
		mu               sync.Mutex
		entered, release chan struct{}
	)
	e := newMoveEnv(t, func(rootB string) fsjournal.FS {
		return hookfs.CrossDevice(rootB, func(op, _, to string) error {
			if op != "rename" || !hookfs.Under(to, rootB) {
				return nil
			}
			mu.Lock()
			in, out := entered, release
			entered, release = nil, nil
			mu.Unlock()
			if in != nil {
				close(in)
				<-out
			}
			return nil
		})
	})
	ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
	defer cancel()

	const srt = "1\n00:00:01,000 --> 00:00:02,000\nHello\n"
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/download":
			_ = json.NewEncoder(w).Encode(map[string]any{"link": srvURL + "/sub.srt"})
		case "/sub.srt":
			_, _ = io.WriteString(w, srt)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL
	subs := subtitle.NewService(e.st, srv.Client(), nil, nil)
	if err := subs.SeedDefaults(ctx); err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(subtitle.OpenSubtitlesSettings{BaseURL: srv.URL, APIKey: "key", Username: "u", Password: "p"})
	if _, err := subs.UpdateProvider(ctx, subtitle.ProviderKindOpenSubtitles, true, 1, cfg); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	entered, release = make(chan struct{}), make(chan struct{})
	in, out := entered, release
	mu.Unlock()
	var once sync.Once
	open := func() { once.Do(func() { close(out) }) }
	t.Cleanup(open)
	dest := filepath.Join(e.rootB, "Arrival (2016)")
	moved := make(chan error, 1)
	go func() {
		_, err := e.move(dest)
		moved <- err
	}()
	select {
	case <-in:
	case err := <-moved:
		t.Fatalf("the move finished without publishing its copy: %v", err)
	case <-ctx.Done():
		t.Fatal("the move never published its copy")
	}
	downloaded := make(chan error, 1)
	go func() {
		_, err := subs.DownloadForMovie(ctx, e.movieID, subtitle.Candidate{ID: "1", FileID: 1, Provider: string(subtitle.ProviderKindOpenSubtitles), Language: "en"})
		downloaded <- err
	}()
	if err := fsjournal.WaitForContention(ctx, e.st, fsjournal.Movie(e.movieID)); err != nil {
		t.Fatalf("the subtitle download did not wait for the move: %v", err)
	}
	open()
	for _, done := range []chan error{moved, downloaded} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("the move or the download did not finish")
		}
	}
	assertContent(t, filepath.Join(dest, "Arrival (2016).en.srt"), srt)
	if _, err := os.Lstat(filepath.Join(e.src, "Arrival (2016).en.srt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("subtitle in the old folder: %v", err)
	}
}

func TestUpdateMovieWithMoveRefusesARegularFileAsTheMoviesFolder(t *testing.T) {
	e := newMoveEnv(t, nil)
	file := filepath.Join(e.rootA, "Arrival.mkv")
	if err := os.WriteFile(file, []byte("not a folder"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.WriterDB().ExecContext(e.ctx, `UPDATE movies SET path = ? WHERE id = ?`, file, e.movieID); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(e.rootB, "Arrival (2016)")
	if _, err := e.move(dest); err == nil {
		t.Fatal("moved a regular file as the movie's folder")
	}
	assertContent(t, file, "not a folder")
	if m, err := e.svc.GetMovie(e.ctx, e.movieID); err != nil || m.Path != file {
		t.Fatalf("movie path = %q, %v; want it unchanged", m.Path, err)
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination after a refused move: %v", err)
	}
	if open, err := e.st.ReadQueries().ListOpenFileOps(e.ctx); err != nil || len(open) != 0 {
		t.Fatalf("open ops = %d, %v", len(open), err)
	}
}
