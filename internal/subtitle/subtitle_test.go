package subtitle

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestComputeOpenSubtitlesHash(t *testing.T) {
	dir := t.TempDir()
	small := filepath.Join(dir, "tiny.mkv")
	if err := os.WriteFile(small, []byte("too small"), 0o644); err != nil {
		t.Fatal(err)
	}
	if h, _, err := ComputeOpenSubtitlesHash(small); err != nil || h != "" {
		t.Fatalf("expected empty hash for file smaller than 64 KiB, got %q err=%v", h, err)
	}

	// Deterministic 131072-byte file (two 64 KiB blocks of zeros): hash == file size == 0x20000.
	video := filepath.Join(dir, "movie.mkv")
	buf := make([]byte, 128*1024)
	if err := os.WriteFile(video, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	h, size, err := ComputeOpenSubtitlesHash(video)
	if err != nil {
		t.Fatalf("ComputeOpenSubtitlesHash: %v", err)
	}
	if size != 128*1024 || h != "0000000000020000" {
		t.Fatalf("got hash=%q size=%d, want 0000000000020000 / 131072", h, size)
	}

	// Put 1 in the first uint64 and 2 in the last uint64 => 0x20000 + 1 + 2 = 0x20003.
	binary.LittleEndian.PutUint64(buf[0:8], 1)
	binary.LittleEndian.PutUint64(buf[len(buf)-8:], 2)
	if err := os.WriteFile(video, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	h2, _, err := ComputeOpenSubtitlesHash(video)
	if err != nil {
		t.Fatalf("ComputeOpenSubtitlesHash: %v", err)
	}
	if h2 != "0000000000020003" {
		t.Fatalf("got hash %q, want 0000000000020003", h2)
	}
}

func TestScanAndMissingAndSidecars(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "Dune (2021).mkv")
	if err := os.WriteFile(video, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dune (2021).en.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dune (2021).sr.hi.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\n[music]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Unrelated file should be ignored.
	if err := os.WriteFile(filepath.Join(dir, "Other Movie.en.srt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	mi := &domain.MediaInfo{
		SubtitleStreams: []domain.SubtitleStream{
			{Language: "deu", Format: "subrip", Forced: false, HearingImpaired: false},
			{Language: "eng", Format: "subrip", Forced: true, HearingImpaired: false},
		},
	}

	subs := ScanVideoSubtitles(video, mi, DefaultSettings())
	if len(subs) != 4 {
		t.Fatalf("got %d subs (%+v), want 4", len(subs), subs)
	}

	prof := Profile{
		Name: "Balkan+EN",
		Items: []LanguageItem{
			{Code2: "en"},
			{Code2: "de"},
			{Code2: "sr"}, // existing sr is HI only, so non-HI sr is still missing
			{Code2: "fr"},
		},
	}
	missing := ComputeMissingLanguages(prof, subs)
	if len(missing) != 2 || missing[0].Code2 != "sr" || missing[1].Code2 != "fr" {
		t.Fatalf("unexpected missing: %+v", missing)
	}

	// Cutoff language satisfied => nothing missing.
	prof.CutoffCode2 = "en"
	if m := ComputeMissingLanguages(prof, subs); len(m) != 0 {
		t.Fatalf("expected 0 missing when cutoff satisfied, got %+v", m)
	}

	// BuildSidecarPath and sidecar deletion safety checks.
	sidecar, err := BuildSidecarPath(video, "fr", true, false, false)
	if err != nil {
		t.Fatalf("BuildSidecarPath: %v", err)
	}
	if filepath.Base(sidecar) != "Dune (2021).fr.forced.srt" {
		t.Fatalf("unexpected sidecar path: %s", sidecar)
	}
	if err := checkSidecarDeletion(video, filepath.Join(filepath.Dir(dir), "escape.srt")); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath for path outside video dir, got %v", err)
	}
	if err := checkSidecarDeletion(video, video); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath for deleting video itself, got %v", err)
	}
}

func TestPostProcessEncodingsAndHI(t *testing.T) {
	// UTF-16 LE BOM with CRLF and HI tags.
	text := "1\r\n00:00:01,000 --> 00:00:03,000\r\n[DOOR SLAMS] JOHN: Hello!\r\n\r\n2\r\n00:00:04,000 --> 00:00:06,000\r\n♪ singing ♪\r\n"
	u16 := utf16.Encode([]rune(text))
	var raw bytes.Buffer
	raw.Write([]byte{0xFF, 0xFE})
	for _, c := range u16 {
		_ = binary.Write(&raw, binary.LittleEndian, c)
	}

	cfg := DefaultSettings()
	cfg.StripHearingImpaired = true
	out := string(PostProcess(raw.Bytes(), cfg))
	if strings.Contains(out, "[DOOR SLAMS]") || strings.Contains(out, "JOHN:") || strings.Contains(out, "♪") {
		t.Fatalf("HI markers were not stripped: %q", out)
	}
	if !strings.Contains(out, "Hello!") {
		t.Fatalf("expected dialogue to remain, got %q", out)
	}

	// Windows-1252 single byte 0x80 => €
	cp := []byte("1\r\n00:00:01,000 --> 00:00:02,000\r\nPrice: 10\x80\r\n")
	outCP := string(PostProcess(cp, DefaultSettings()))
	if !strings.Contains(outCP, "10€") {
		t.Fatalf("expected UTF-8 euro symbol, got %q", outCP)
	}
}

func TestScoreCandidate(t *testing.T) {
	target := SearchTarget{
		MediaType:     domain.MediaTypeSeries,
		SeriesTitle:   "Severance",
		SeasonNumber:  2,
		EpisodeNumber: 1,
		SceneName:     "Severance.S02E01.1080p.ATVP.WEB-DL.DDP5.1.H.264-FLUX",
		ReleaseGroup:  "FLUX",
		Source:        "webdl",
		Resolution:    "1080p",
		VideoCodec:    "H.264",
	}
	desired := LanguageItem{Code2: "en"}

	cGood := Candidate{Language: "en", ReleaseInfo: "Severance.S02E01.1080p.WEB-DL.H264-FLUX"}
	ScoreCandidate(target, desired, &cGood)
	if cGood.Score < 80 {
		t.Fatalf("expected high score for matching release, got %d (%v)", cGood.Score, cGood.Matches)
	}

	cHash := Candidate{Language: "en", HashMatched: true}
	ScoreCandidate(target, desired, &cHash)
	if cHash.Score != 100 {
		t.Fatalf("expected 100 for hash match, got %d", cHash.Score)
	}

	cForcedMismatch := Candidate{Language: "en", Forced: true, ReleaseInfo: "Generic"}
	ScoreCandidate(target, desired, &cForcedMismatch)
	if cForcedMismatch.Score >= cGood.Score {
		t.Fatalf("forced mismatch should score much lower: %d vs %d", cForcedMismatch.Score, cGood.Score)
	}
}

func TestOpenSubtitlesProvider(t *testing.T) {
	var loginCalls atomic.Int32
	var dlCalls atomic.Int32
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Api-Key") != "test-api-key" && r.URL.Path != "/files/sub.srt" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/login":
			n := loginCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":    "jwt-token-" + string('0'+n),
				"base_url": "vip.example.invalid",
			})
		case "/subtitles":
			if r.URL.Query().Get("imdb_id") != "1160419" {
				t.Errorf("unexpected imdb_id: %q", r.URL.Query().Get("imdb_id"))
			}
			if r.URL.Query().Get("moviehash") != "0000000000020000" {
				t.Errorf("unexpected moviehash: %q", r.URL.Query().Get("moviehash"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id": "sub-1",
						"attributes": map[string]any{
							"language":           "en",
							"release":            "Dune.2021.1080p.WEB-DL-FLUX",
							"hearing_impaired":   false,
							"foreign_parts_only": false,
							"moviehash_match":    true,
							"url":                "https://opensubtitles.com/sub/1",
							"uploader":           map[string]any{"name": "tester"},
							"files":              []map[string]any{{"file_id": 777, "file_name": "dune.srt"}},
						},
					},
				},
			})
		case "/download":
			// First call returns 401 to verify automatic re-login retry.
			if dlCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"link":      srvURL + "/files/sub.srt",
				"remaining": 99,
			})
		case "/files/sub.srt":
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nDune subtitle\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	prov := NewOpenSubtitlesProvider(OpenSubtitlesSettings{
		BaseURL:  srv.URL,
		APIKey:   "test-api-key",
		Username: "user",
		Password: "secret",
		UseHash:  true,
	}, srv.Client())

	ctx := context.Background()
	if err := prov.Test(ctx); err != nil {
		t.Fatalf("Test failed: %v", err)
	}

	cands, err := prov.Search(ctx, SearchTarget{
		MediaType: domain.MediaTypeMovie,
		Title:     "Dune",
		IMDbID:    "tt1160419",
		FileHash:  "0000000000020000",
	}, []LanguageItem{{Code2: "en"}})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(cands) != 1 || cands[0].FileID != 777 || !cands[0].HashMatched {
		t.Fatalf("unexpected candidates: %+v", cands)
	}

	data, err := prov.Download(ctx, cands[0])
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if !strings.Contains(string(data), "Dune subtitle") {
		t.Fatalf("unexpected subtitle bytes: %q", string(data))
	}
	if loginCalls.Load() != 2 {
		t.Fatalf("expected 2 login calls (initial + 401 retry), got %d", loginCalls.Load())
	}
}

func TestGestdownProvider(t *testing.T) {
	var getCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/shows/search/Breaking Bad":
			_ = json.NewEncoder(w).Encode(map[string]any{"shows": []map[string]any{{"id": "bb-uuid", "name": "Breaking Bad"}}})
		case "/shows/external/tvdb/81189":
			_ = json.NewEncoder(w).Encode(map[string]any{"shows": []map[string]any{{"id": "bb-uuid", "name": "Breaking Bad", "tvDbId": 81189}}})
		case "/subtitles/get/bb-uuid/1/1/eng":
			// First call returns 423 (cache refresh), second succeeds.
			if getCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusLocked)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"matchingSubtitles": []map[string]any{
					{
						"subtitleId":      "gd-1",
						"version":         "NTb",
						"completed":       true,
						"hearingImpaired": false,
						"language":        "English",
						"downloadUri":     "/subtitles/download/gd-1",
						"qualities":       []string{"1080p", "WEB-DL"},
					},
					{
						"subtitleId":  "gd-incomplete",
						"version":     "WIP",
						"completed":   false,
						"language":    "English",
						"downloadUri": "/subtitles/download/gd-incomplete",
					},
				},
			})
		case "/subtitles/download/gd-1":
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:03,000\nSay my name.\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	prov := NewGestdownProvider(GestdownSettings{BaseURL: srv.URL}, srv.Client())
	prov.retryWait = 10 * time.Millisecond

	ctx := context.Background()
	if err := prov.Test(ctx); err != nil {
		t.Fatalf("Test failed: %v", err)
	}
	cands, err := prov.Search(ctx, SearchTarget{
		MediaType:     domain.MediaTypeSeries,
		SeriesTitle:   "Breaking Bad",
		TVDBID:        81189,
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}, []LanguageItem{{Code2: "en"}})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(cands) != 1 || cands[0].ID != "gd-1" {
		t.Fatalf("expected 1 completed candidate, got %+v", cands)
	}
	raw, err := prov.Download(ctx, cands[0])
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if !strings.Contains(string(raw), "Say my name.") {
		t.Fatalf("unexpected download content: %q", string(raw))
	}
}

func TestTVSubtitlesProvider(t *testing.T) {
	// Prepare real in-memory ZIP archive containing an SRT file.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	zf, err := zw.Create("Severance.S01E01.srt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = zf.Write([]byte("1\n00:00:01,000 --> 00:00:03,000\nWho are you?\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, "<html>tvsubtitles</html>")
		case "/search1.php":
			_, _ = io.WriteString(w, `<ul><li><a href="/tvshow-312.html">Severance (2022-2026)</a></li></ul>`)
		case "/tvshow-312-1.html":
			_, _ = io.WriteString(w, `<table id="table5"><tr><td>1x01</td><td><a href="episode-9001.html">Good News About Hell</a></td></tr></table>`)
		case "/episode-9001.html":
			_, _ = io.WriteString(w, `<a href="/subtitle-55123.html"><div class="subtitlen"><h5><img src="images/flags/en.gif"/> Severance.S01E01.1080p.WEB-DL</h5><p title="rip">ATVP</p><p title="author">alice</p></div></a>`)
		case "/download-55123.html":
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zipBuf.Bytes())
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	prov := NewTVSubtitlesProvider(TVSubtitlesSettings{BaseURL: srv.URL}, srv.Client())
	ctx := context.Background()
	if err := prov.Test(ctx); err != nil {
		t.Fatalf("Test failed: %v", err)
	}
	cands, err := prov.Search(ctx, SearchTarget{
		MediaType:     domain.MediaTypeSeries,
		SeriesTitle:   "Severance",
		Year:          2022,
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}, []LanguageItem{{Code2: "en"}})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(cands) != 1 || cands[0].ID != "55123" || cands[0].Uploader != "alice" {
		t.Fatalf("unexpected tvsubtitles candidates: %+v", cands)
	}
	raw, err := prov.Download(ctx, cands[0])
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if !strings.Contains(string(raw), "Who are you?") {
		t.Fatalf("expected extracted SRT from zip, got %q", string(raw))
	}
}

func TestServiceEndToEnd(t *testing.T) {
	dir := libraryDir(t)
	dbPath := filepath.Join(dir, "telecine.db")
	ctx := context.Background()

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	addRootFolders(t, st, filepath.Join(dir, "movies"))
	defer func() { _ = st.Close() }()

	var srvURL string
	mockOS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/subtitles":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id": "os-1",
						"attributes": map[string]any{
							"language":        "en",
							"release":         "Arrival.2016.1080p.WEB-DL-FLUX",
							"moviehash_match": true,
							"files":           []map[string]any{{"file_id": 101, "file_name": "arrival.srt"}},
						},
					},
				},
			})
		case "/download":
			_ = json.NewEncoder(w).Encode(map[string]any{"link": srvURL + "/dl/101.srt"})
		case "/dl/101.srt":
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:03,000\nLanguage is the first weapon.\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockOS.Close()
	srvURL = mockOS.URL

	svc := NewService(st, mockOS.Client(), nil, nil)
	if err := svc.SeedDefaults(ctx); err != nil {
		t.Fatalf("SeedDefaults: %v", err)
	}

	// Configure OpenSubtitles provider with secrets and verify masking + secret preservation.
	osCfgJSON, _ := json.Marshal(OpenSubtitlesSettings{
		BaseURL:  mockOS.URL,
		APIKey:   "super-secret-key",
		Username: "alice",
		Password: "super-secret-password",
		UseHash:  true,
	})
	updated, err := svc.UpdateProvider(ctx, ProviderKindOpenSubtitles, true, 1, osCfgJSON)
	if err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}
	if strings.Contains(string(updated.Settings), "super-secret") {
		t.Fatalf("secret leaked in UpdateProvider response: %s", string(updated.Settings))
	}

	// Update again sending masked placeholder; saved credentials must remain intact!
	maskedJSON, _ := json.Marshal(OpenSubtitlesSettings{
		BaseURL:  mockOS.URL,
		APIKey:   secretMask,
		Username: "alice",
		Password: secretMask,
		UseHash:  true,
	})
	if _, err := svc.UpdateProvider(ctx, ProviderKindOpenSubtitles, true, 1, maskedJSON); err != nil {
		t.Fatalf("UpdateProvider masked: %v", err)
	}
	if err := svc.TestProvider(ctx, ProviderKindOpenSubtitles, nil); err != nil {
		t.Fatalf("TestProvider failed after masked update: %v", err)
	}

	// Disable gestdown & tvsubtitles so tests stay 100% offline.
	_, _ = svc.UpdateProvider(ctx, ProviderKindGestdown, false, 2, json.RawMessage(`{}`))
	_, _ = svc.UpdateProvider(ctx, ProviderKindTVSubtitles, false, 3, json.RawMessage(`{}`))

	// Seed a movie + video file on disk.
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:            "HD-1080p",
		UpgradeAllowed:  1,
		Cutoff:          4,
		ItemsJson:       `[]`,
		FormatItemsJson: `[]`,
		LanguageID:      1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	movieDir := filepath.Join(dir, "movies", "Arrival (2016)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	videoPath := filepath.Join(movieDir, "Arrival (2016).mkv")
	if err := os.WriteFile(videoPath, make([]byte, 128*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	movie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              329865,
		ImdbID:              "tt2543164",
		Title:               "Arrival",
		OriginalTitle:       "Arrival",
		SortTitle:           "arrival",
		CleanTitle:          "arrival",
		Year:                2016,
		Status:              "released",
		MinimumAvailability: "released",
		Monitored:           1,
		Path:                movieDir,
		RootFolderPath:      filepath.Join(dir, "movies"),
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          `[]`,
		RatingsJson:         `{}`,
		ImagesJson:          `[]`,
		AddedAt:             time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	if _, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movie.ID,
		RelativePath:  "Arrival (2016).mkv",
		Path:          videoPath,
		Size:          128 * 1024,
		DateAdded:     time.Now().UTC().Format(time.RFC3339),
		SceneName:     "Arrival.2016.1080p.WEB-DL-FLUX",
		ReleaseGroup:  "FLUX",
		QualityJson:   `{"quality":{"id":3,"name":"WEBDL-1080p","source":"webdl","resolution":1080}}`,
		LanguagesJson: `[]`,
		MediaInfoJson: sql.NullString{String: `{}`, Valid: true},
	}); err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// Wanted list must include Arrival missing English.
	wanted, err := svc.ListWanted(ctx, "movie")
	if err != nil {
		t.Fatalf("ListWanted: %v", err)
	}
	if len(wanted) != 1 || wanted[0].MovieID != movie.ID || len(wanted[0].Missing) != 1 {
		t.Fatalf("unexpected wanted list: %+v", wanted)
	}

	// Auto-search downloads .en.srt, clears wanted list, and writes history.
	res, err := svc.AutoSearchMovie(ctx, movie.ID)
	if err != nil {
		t.Fatalf("AutoSearchMovie: %v", err)
	}
	if len(res.Downloaded) != 1 || len(res.Missing) != 0 {
		t.Fatalf("unexpected AutoSearchMovie result: %+v", res)
	}
	if _, err := os.Stat(res.Downloaded[0].Path); err != nil {
		t.Fatalf("expected sidecar on disk at %s: %v", res.Downloaded[0].Path, err)
	}

	wantedAfter, err := svc.ListWanted(ctx, "movie")
	if err != nil {
		t.Fatalf("ListWanted after: %v", err)
	}
	if len(wantedAfter) != 0 {
		t.Fatalf("expected 0 wanted after download, got %+v", wantedAfter)
	}

	hist, total, err := svc.ListHistory(ctx, 1, 25)
	if err != nil || total != 1 || len(hist) != 1 || hist[0].Action != "downloaded" {
		t.Fatalf("unexpected history: total=%d items=%+v err=%v", total, hist, err)
	}

	// Blocklist candidate 101 and verify it disappears from search results.
	mid := movie.ID
	if _, err := svc.BlocklistAdd(ctx, BlocklistItem{
		MediaType:     "movie",
		MovieID:       &mid,
		Provider:      string(ProviderKindOpenSubtitles),
		ProviderSubID: "101",
		Language:      "en",
	}); err != nil {
		t.Fatalf("BlocklistAdd: %v", err)
	}
	candsAfterBlock, err := svc.SearchMovie(ctx, movie.ID, "en")
	if err != nil {
		t.Fatalf("SearchMovie after blocklist: %v", err)
	}
	if len(candsAfterBlock) != 0 {
		t.Fatalf("expected blocklisted candidate to be filtered out, got %+v", candsAfterBlock)
	}

	subPath := res.Downloaded[0].Path
	before, err := os.ReadFile(subPath)
	if err != nil {
		t.Fatal(err)
	}
	held, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(movie.ID))
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	if err := svc.DeleteMovieSubtitle(waitCtx, movie.ID, subPath); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DeleteMovieSubtitle while the movie is locked = %v, want it to wait for the lock", err)
	}
	cancel()
	held.Unlock()
	if after, err := os.ReadFile(subPath); err != nil || string(after) != string(before) {
		t.Fatalf("subtitle changed without movie lock: %v", err)
	}

	// Delete sidecar and verify removal.
	if err := svc.DeleteMovieSubtitle(ctx, movie.ID, subPath); err != nil {
		t.Fatalf("DeleteMovieSubtitle: %v", err)
	}
	if _, err := os.Stat(res.Downloaded[0].Path); !os.IsNotExist(err) {
		t.Fatalf("expected sidecar to be removed")
	}
}

func TestBuildSidecarPathTraversalAndValidation(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "Movie (2024).mkv")

	badLangs := []string{
		"/../../../tmp/pwn",
		"../evil",
		`..\evil`,
		"en-/../../../tmp/pwn",
		"en/../../pwn",
		"",
		"   ",
		"not-a-real-lang",
	}
	for _, bad := range badLangs {
		got, err := BuildSidecarPath(video, bad, false, false, false)
		if !errors.Is(err, ErrInvalidSubtitlePath) {
			t.Fatalf("BuildSidecarPath(%q) = (%q, %v), want ErrInvalidSubtitlePath", bad, got, err)
		}
		// Even with singleNoSuffix=true, invalid language codes must be rejected.
		got, err = BuildSidecarPath(video, bad, false, false, true)
		if !errors.Is(err, ErrInvalidSubtitlePath) {
			t.Fatalf("BuildSidecarPath(%q, singleNoSuffix=true) = (%q, %v), want ErrInvalidSubtitlePath", bad, got, err)
		}
	}

	okPath, err := BuildSidecarPath(video, "eng", false, true, false)
	if err != nil {
		t.Fatalf("BuildSidecarPath valid: %v", err)
	}
	if filepath.Dir(okPath) != filepath.Clean(dir) || filepath.Base(okPath) != "Movie (2024).en.hi.srt" {
		t.Fatalf("unexpected valid sidecar path: %q", okPath)
	}
}

func TestDownloadForMovieRejectsTraversalLanguage(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	var downloadHits atomic.Int32
	mockOS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloadHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer mockOS.Close()

	svc := NewService(st, mockOS.Client(), nil, nil)
	if err := svc.SeedDefaults(ctx); err != nil {
		t.Fatalf("SeedDefaults: %v", err)
	}
	osCfgJSON, _ := json.Marshal(OpenSubtitlesSettings{
		BaseURL:  mockOS.URL,
		APIKey:   "key",
		Username: "u",
		Password: "p",
	})
	if _, err := svc.UpdateProvider(ctx, ProviderKindOpenSubtitles, true, 1, osCfgJSON); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}

	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD", UpgradeAllowed: 1, Cutoff: 4, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	movieDir := filepath.Join(dir, "movies", "Test (2024)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	videoPath := filepath.Join(movieDir, "Test (2024).mkv")
	if err := os.WriteFile(videoPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	movie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 1, ImdbID: "tt0000001", Title: "Test", OriginalTitle: "Test", SortTitle: "test", CleanTitle: "test",
		Year: 2024, Status: "released", MinimumAvailability: "released", Monitored: 1,
		Path: movieDir, RootFolderPath: filepath.Join(dir, "movies"), QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`, AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	if _, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: "Test (2024).mkv", Path: videoPath, Size: 5,
		DateAdded: time.Now().UTC().Format(time.RFC3339), QualityJson: `{}`, LanguagesJson: `[]`,
	}); err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	_, err = svc.DownloadForMovie(ctx, movie.ID, Candidate{
		ID:       "1",
		Provider: string(ProviderKindOpenSubtitles),
		Language: "/../../../tmp/pwn",
		FileID:   1,
	})
	if !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath, got %v", err)
	}
	if downloadHits.Load() != 0 {
		t.Fatalf("expected provider not to be called for invalid language, got %d hits", downloadHits.Load())
	}
}

func TestGestdownDownloadOriginAndRedirectGuard(t *testing.T) {
	var victimHits atomic.Int32
	victim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		victimHits.Add(1)
		_, _ = io.WriteString(w, "internal secret")
	}))
	defer victim.Close()

	providerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subtitles/download/ok":
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nOK\n")
		case "/subtitles/download/same-origin-redirect":
			http.Redirect(w, r, "/subtitles/download/ok", http.StatusFound)
		case "/subtitles/download/cross-origin-redirect":
			http.Redirect(w, r, victim.URL+"/secret", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer providerSrv.Close()

	prov := NewGestdownProvider(GestdownSettings{BaseURL: providerSrv.URL}, providerSrv.Client())
	ctx := context.Background()

	// Rejected SSRF URLs: external, loopback (different port), cloud metadata, scheme-relative, userinfo, cross-origin redirect.
	blockedURLs := []string{
		"https://evil.example/sub.srt",
		victim.URL + "/secret",
		"http://169.254.169.254/latest/meta-data/",
		"//evil.example/sub.srt",
		"https://" + strings.TrimPrefix(providerSrv.URL, "http://") + "/subtitles/download/ok",
		"http://user@" + strings.TrimPrefix(providerSrv.URL, "http://") + "/subtitles/download/ok",
		"/subtitles/download/cross-origin-redirect",
	}
	for _, bad := range blockedURLs {
		_, err := prov.Download(ctx, Candidate{ID: "x", DownloadURL: bad})
		if !errors.Is(err, ErrInvalidDownloadURL) {
			t.Fatalf("Gestdown Download(%q) err=%v, want ErrInvalidDownloadURL", bad, err)
		}
	}
	if victimHits.Load() != 0 {
		t.Fatalf("expected 0 hits on victim server, got %d", victimHits.Load())
	}

	// Same-origin absolute URL (case-insensitive scheme/host) and same-origin redirect must succeed.
	upperOriginURL := strings.ToUpper(providerSrv.URL) + "/subtitles/download/ok"
	for _, good := range []string{upperOriginURL, "/subtitles/download/same-origin-redirect"} {
		body, err := prov.Download(ctx, Candidate{ID: "ok", DownloadURL: good})
		if err != nil {
			t.Fatalf("Gestdown Download(%q) unexpected error: %v", good, err)
		}
		if !strings.Contains(string(body), "OK") {
			t.Fatalf("Gestdown Download(%q) unexpected body: %q", good, string(body))
		}
	}
}

func TestTVSubtitlesDownloadOriginAndRedirectGuard(t *testing.T) {
	var victimHits atomic.Int32
	victim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		victimHits.Add(1)
		_, _ = io.WriteString(w, "internal secret")
	}))
	defer victim.Close()

	providerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download-123.html":
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nTV OK\n")
		case "/download-same-redirect.html":
			http.Redirect(w, r, "/download-123.html", http.StatusFound)
		case "/download-cross-redirect.html":
			http.Redirect(w, r, victim.URL+"/secret", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer providerSrv.Close()

	prov := NewTVSubtitlesProvider(TVSubtitlesSettings{BaseURL: providerSrv.URL}, providerSrv.Client())
	ctx := context.Background()

	blockedCases := []Candidate{
		{ID: "123", DownloadURL: "https://evil.example/download-123.html"},
		{ID: "123", DownloadURL: victim.URL + "/secret"},
		{ID: "123", DownloadURL: "http://169.254.169.254/latest/meta-data/"},
		{ID: "123", DownloadURL: "//evil.example/download-123.html"},
		{ID: "123", DownloadURL: providerSrv.URL + "/download-cross-redirect.html"},
		{ID: "../evil", DownloadURL: ""},
	}
	for _, c := range blockedCases {
		_, err := prov.Download(ctx, c)
		if !errors.Is(err, ErrInvalidDownloadURL) {
			t.Fatalf("TVSubtitles Download(%+v) err=%v, want ErrInvalidDownloadURL", c, err)
		}
	}
	if victimHits.Load() != 0 {
		t.Fatalf("expected 0 hits on victim server, got %d", victimHits.Load())
	}

	for _, c := range []Candidate{
		{ID: "123", DownloadURL: ""},
		{ID: "123", DownloadURL: strings.ToUpper(providerSrv.URL) + "/download-123.html"},
		{ID: "123", DownloadURL: providerSrv.URL + "/download-same-redirect.html"},
	} {
		body, err := prov.Download(ctx, c)
		if err != nil {
			t.Fatalf("TVSubtitles Download(%+v) unexpected error: %v", c, err)
		}
		if !strings.Contains(string(body), "TV OK") {
			t.Fatalf("TVSubtitles Download(%+v) unexpected body: %q", c, string(body))
		}
	}
}

func TestScanVideoSubtitlesUnicodeCaseFold(t *testing.T) {
	// U+212A Kelvin sign 'K' (3 bytes) folds to 'k' (1 byte).
	kelvinDir := t.TempDir()
	kelvinVideo := filepath.Join(kelvinDir, "\u212a.mkv")
	if err := os.WriteFile(kelvinVideo, []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kelvinDir, "k.srt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kelvinDir, "k.fr.forced.srt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	subs := ScanVideoSubtitles(kelvinVideo, nil, DefaultSettings())
	if len(subs) != 2 {
		t.Fatalf("expected 2 subs for Kelvin sign stem, got %+v", subs)
	}
	lang, forced, hi := parseSidecarSuffixFromPath(kelvinVideo, filepath.Join(kelvinDir, "k.fr.forced.srt"))
	if lang != "fr" || !forced || hi {
		t.Fatalf("unexpected Kelvin suffix parse: lang=%q forced=%v hi=%v", lang, forced, hi)
	}

	// U+0130 'İ' (2 bytes) folds via strings.ToLower to 'i' (1 byte).
	dottedDir := t.TempDir()
	dottedVideo := filepath.Join(dottedDir, "\u0130.mkv")
	if err := os.WriteFile(dottedVideo, []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dottedDir, "i.srt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dottedDir, "i.tr.hi.srt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	subs2 := ScanVideoSubtitles(dottedVideo, nil, DefaultSettings())
	if len(subs2) != 2 {
		t.Fatalf("expected 2 subs for U+0130 stem, got %+v", subs2)
	}
	lang2, forced2, hi2 := parseSidecarSuffixFromPath(dottedVideo, filepath.Join(dottedDir, "i.tr.hi.srt"))
	if lang2 != "tr" || forced2 || !hi2 {
		t.Fatalf("unexpected U+0130 suffix parse: lang=%q forced=%v hi=%v", lang2, forced2, hi2)
	}

	// Multi-rune U+0130 stem with lowercase ASCII sidecar.
	cityDir := t.TempDir()
	cityVideo := filepath.Join(cityDir, "\u0130stanbul.mkv")
	if err := os.WriteFile(cityVideo, []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityDir, "istanbul.tr.hi.srt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	subs3 := ScanVideoSubtitles(cityVideo, nil, DefaultSettings())
	if len(subs3) != 1 || subs3[0].Language != "tr" || !subs3[0].HI {
		t.Fatalf("unexpected subs for multi-rune U+0130 stem: %+v", subs3)
	}
}

func TestSidecarDeletionRefusesOtherVideosFilesAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	outsideDir := t.TempDir()

	ep1Video := filepath.Join(dir, "Show.S01E01.mkv")
	ep1Sub := filepath.Join(dir, "Show.S01E01.en.srt")
	ep2Sub := filepath.Join(dir, "Show.S01E02.en.srt")
	ep10Sub := filepath.Join(dir, "Show.S01E010.en.srt")
	outsideTarget := filepath.Join(outsideDir, "victim.srt")
	symlinkSub := filepath.Join(dir, "Show.S01E01.fr.srt")
	danglingLink := filepath.Join(dir, "Show.S01E01.de.srt")

	for _, f := range []string{ep1Video, ep1Sub, ep2Sub, ep10Sub, outsideTarget} {
		if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideTarget, symlinkSub); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "missing.srt"), danglingLink); err != nil {
		t.Fatal(err)
	}

	// Another episode's subtitle in the same directory must be rejected.
	if err := checkSidecarDeletion(ep1Video, ep2Sub); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath deleting other episode sub, got %v", err)
	}
	if _, err := os.Stat(ep2Sub); err != nil {
		t.Fatalf("other episode subtitle should still exist: %v", err)
	}

	// Prefix collision without dot boundary (S01E01 vs S01E010) must be rejected.
	if err := checkSidecarDeletion(ep1Video, ep10Sub); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath deleting prefix-colliding sub, got %v", err)
	}

	// Symlink (live or dangling) must be rejected without touching the link or its target.
	if err := checkSidecarDeletion(ep1Video, symlinkSub); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath deleting symlink sub, got %v", err)
	}
	if _, err := os.Lstat(symlinkSub); err != nil {
		t.Fatalf("symlink should not have been removed: %v", err)
	}
	if _, err := os.Stat(outsideTarget); err != nil {
		t.Fatalf("symlink target should not have been removed: %v", err)
	}
	if err := checkSidecarDeletion(ep1Video, danglingLink); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath deleting dangling symlink, got %v", err)
	}

	// A sidecar owned by ep1Video may be deleted.
	if err := checkSidecarDeletion(ep1Video, ep1Sub); err != nil {
		t.Fatalf("valid sidecar refused: %v", err)
	}
}

func TestScoreCandidateHashMatchPenalties(t *testing.T) {
	target := SearchTarget{
		MediaType: domain.MediaTypeMovie,
		Title:     "Dune",
	}
	desired := LanguageItem{Code2: "en", Forced: false, HI: false}

	exact := Candidate{Language: "en", HashMatched: true, HI: false, Forced: false}
	ScoreCandidate(target, desired, &exact)
	if exact.Score != 100 {
		t.Fatalf("expected 100 for exact hash match, got %d", exact.Score)
	}

	hiMismatch := Candidate{Language: "en", HashMatched: true, HI: true, Forced: false}
	ScoreCandidate(target, desired, &hiMismatch)
	if hiMismatch.Score != 90 {
		t.Fatalf("expected 90 for hash match with HI mismatch, got %d", hiMismatch.Score)
	}

	forcedMismatch := Candidate{Language: "en", HashMatched: true, HI: false, Forced: true}
	ScoreCandidate(target, desired, &forcedMismatch)
	if forcedMismatch.Score != 70 {
		t.Fatalf("expected 70 for hash match with Forced mismatch, got %d", forcedMismatch.Score)
	}

	bothMismatch := Candidate{Language: "en", HashMatched: true, HI: true, Forced: true}
	ScoreCandidate(target, desired, &bothMismatch)
	if bothMismatch.Score != 60 {
		t.Fatalf("expected 60 for hash match with HI+Forced mismatch, got %d", bothMismatch.Score)
	}
}

func TestAutoSearchSkipsHICandidatesWhenNotWanted(t *testing.T) {
	dir := libraryDir(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	addRootFolders(t, st, filepath.Join(dir, "movies"))
	defer func() { _ = st.Close() }()

	var dlCount atomic.Int32
	var includeNonHI atomic.Bool
	var srvURL string
	mockOS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/subtitles":
			data := []map[string]any{
				{
					"id": "hi-only",
					"attributes": map[string]any{
						"language":         "en",
						"release":          "Loop.2024.1080p.WEB-DL-FLUX",
						"hearing_impaired": true,
						"moviehash_match":  true,
						"files":            []map[string]any{{"file_id": 501, "file_name": "loop.hi.srt"}},
					},
				},
			}
			if includeNonHI.Load() {
				data = append(data, map[string]any{
					"id": "non-hi",
					"attributes": map[string]any{
						"language":         "en",
						"release":          "Loop.2024.1080p.WEB-DL-FLUX",
						"hearing_impaired": false,
						"moviehash_match":  false,
						"files":            []map[string]any{{"file_id": 502, "file_name": "loop.en.srt"}},
					},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case "/download":
			dlCount.Add(1)
			var reqBody struct {
				FileID int64 `json:"file_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			if reqBody.FileID == 502 {
				_ = json.NewEncoder(w).Encode(map[string]any{"link": srvURL + "/dl/502.srt"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"link": srvURL + "/dl/501.srt"})
		case "/dl/501.srt":
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\n[MUSIC]\n")
		case "/dl/502.srt":
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nClean dialogue\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockOS.Close()
	srvURL = mockOS.URL

	svc := NewService(st, mockOS.Client(), nil, nil)
	if err := svc.SeedDefaults(ctx); err != nil {
		t.Fatalf("SeedDefaults: %v", err)
	}
	osCfgJSON, _ := json.Marshal(OpenSubtitlesSettings{
		BaseURL:  mockOS.URL,
		APIKey:   "k",
		Username: "u",
		Password: "p",
		UseHash:  true,
	})
	_, _ = svc.UpdateProvider(ctx, ProviderKindOpenSubtitles, true, 1, osCfgJSON)
	_, _ = svc.UpdateProvider(ctx, ProviderKindGestdown, false, 2, json.RawMessage(`{}`))
	_, _ = svc.UpdateProvider(ctx, ProviderKindTVSubtitles, false, 3, json.RawMessage(`{}`))

	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD", UpgradeAllowed: 1, Cutoff: 4, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	movieDir := filepath.Join(dir, "movies", "Loop (2024)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	videoPath := filepath.Join(movieDir, "Loop (2024).mkv")
	if err := os.WriteFile(videoPath, make([]byte, 128*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	movie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 2, ImdbID: "tt0000002", Title: "Loop", OriginalTitle: "Loop", SortTitle: "loop", CleanTitle: "loop",
		Year: 2024, Status: "released", MinimumAvailability: "released", Monitored: 1,
		Path: movieDir, RootFolderPath: filepath.Join(dir, "movies"), QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`, AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: "Loop (2024).mkv", Path: videoPath, Size: 128 * 1024,
		DateAdded: time.Now().UTC().Format(time.RFC3339), SceneName: "Loop.2024.1080p.WEB-DL-FLUX", ReleaseGroup: "FLUX",
		QualityJson: `{"quality":{"id":3,"name":"WEBDL-1080p","source":"webdl","resolution":1080}}`, LanguagesJson: `[]`,
	}); err != nil {
		t.Fatal(err)
	}

	// Default English profile has HI=false, Forced=false; auto-search must NOT download the HI-only candidate.
	res, err := svc.AutoSearchMovie(ctx, movie.ID)
	if err != nil {
		t.Fatalf("AutoSearchMovie: %v", err)
	}
	if len(res.Downloaded) != 0 || dlCount.Load() != 0 {
		t.Fatalf("expected HI candidate to be skipped, got downloaded=%+v dlCount=%d", res.Downloaded, dlCount.Load())
	}
	if len(res.Missing) != 1 || res.Missing[0].Code2 != "en" {
		t.Fatalf("expected en still missing, got %+v", res.Missing)
	}

	// When a non-HI candidate also exists alongside the hash-matched HI candidate,
	// auto-search picks the non-HI one and satisfies Missing so a second run does nothing.
	includeNonHI.Store(true)
	res2, err := svc.AutoSearchMovie(ctx, movie.ID)
	if err != nil {
		t.Fatalf("AutoSearchMovie with non-HI candidate: %v", err)
	}
	if len(res2.Downloaded) != 1 || res2.Downloaded[0].HI || len(res2.Missing) != 0 {
		t.Fatalf("expected non-HI download and 0 missing, got %+v", res2)
	}
	res3, err := svc.AutoSearchMovie(ctx, movie.ID)
	if err != nil {
		t.Fatalf("second AutoSearchMovie: %v", err)
	}
	if len(res3.Downloaded) != 0 || dlCount.Load() != 1 {
		t.Fatalf("expected no re-download on second run, got res=%+v dlCount=%d", res3, dlCount.Load())
	}
}

func TestTVSubtitlesEpisodeCacheRefresh(t *testing.T) {
	var seasonFetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search1.php":
			_, _ = io.WriteString(w, `<ul><li><a href="/tvshow-312.html">Severance (2022)</a></li></ul>`)
		case "/tvshow-312-2.html":
			n := seasonFetches.Add(1)
			if n == 1 {
				// Initially only Episode 1 has aired.
				_, _ = io.WriteString(w, `<table><tr><td>2x01</td><td><a href="episode-9101.html">Ep 1</a></td></tr></table>`)
			} else {
				// Later Episode 2 airs and appears on the season page.
				_, _ = io.WriteString(w, `<table><tr><td>2x01</td><td><a href="episode-9101.html">Ep 1</a></td></tr><tr><td>2x02</td><td><a href="episode-9102.html">Ep 2</a></td></tr></table>`)
			}
		case "/episode-9101.html":
			_, _ = io.WriteString(w, `<a href="/subtitle-1001.html"><div><h5><img src="images/flags/en.gif"/> S02E01</h5></div></a>`)
		case "/episode-9102.html":
			_, _ = io.WriteString(w, `<a href="/subtitle-1002.html"><div><h5><img src="images/flags/en.gif"/> S02E02</h5></div></a>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	prov := NewTVSubtitlesProvider(TVSubtitlesSettings{BaseURL: srv.URL}, srv.Client())
	prov.now = func() time.Time { return now }

	ctx := context.Background()
	ep1Target := SearchTarget{
		MediaType: domain.MediaTypeSeries, SeriesTitle: "Severance", Year: 2022, SeasonNumber: 2, EpisodeNumber: 1,
	}
	ep2Target := SearchTarget{
		MediaType: domain.MediaTypeSeries, SeriesTitle: "Severance", Year: 2022, SeasonNumber: 2, EpisodeNumber: 2,
	}
	langs := []LanguageItem{{Code2: "en"}}

	// Fetch episode 1 -> populates season cache (fetch #1).
	cands, err := prov.Search(ctx, ep1Target, langs)
	if err != nil || len(cands) != 1 || cands[0].ID != "1001" {
		t.Fatalf("ep1 initial search: cands=%+v err=%v", cands, err)
	}
	if seasonFetches.Load() != 1 {
		t.Fatalf("expected 1 season fetch, got %d", seasonFetches.Load())
	}

	// Episode 2 immediately (within 5m missing cooldown) -> does not re-fetch yet.
	cands, err = prov.Search(ctx, ep2Target, langs)
	if err != nil || len(cands) != 0 {
		t.Fatalf("ep2 within cooldown: cands=%+v err=%v", cands, err)
	}
	if seasonFetches.Load() != 1 {
		t.Fatalf("expected cached miss within cooldown, got %d fetches", seasonFetches.Load())
	}

	// Advance clock past missing-episode cooldown (5m) -> refreshes season page and finds newly aired episode 2!
	now = now.Add(6 * time.Minute)
	cands, err = prov.Search(ctx, ep2Target, langs)
	if err != nil || len(cands) != 1 || cands[0].ID != "1002" {
		t.Fatalf("ep2 after cooldown refresh: cands=%+v err=%v", cands, err)
	}
	if seasonFetches.Load() != 2 {
		t.Fatalf("expected 2 season fetches after missing-episode refresh, got %d", seasonFetches.Load())
	}

	// Cached episode within 1h TTL uses cache.
	now = now.Add(30 * time.Minute)
	cands, err = prov.Search(ctx, ep1Target, langs)
	if err != nil || len(cands) != 1 {
		t.Fatalf("ep1 within TTL: cands=%+v err=%v", cands, err)
	}
	if seasonFetches.Load() != 2 {
		t.Fatalf("expected cache hit within TTL, got %d fetches", seasonFetches.Load())
	}

	// Advance clock past 1h TTL -> refreshes season page.
	now = now.Add(35 * time.Minute)
	cands, err = prov.Search(ctx, ep1Target, langs)
	if err != nil || len(cands) != 1 {
		t.Fatalf("ep1 after TTL expiry: cands=%+v err=%v", cands, err)
	}
	if seasonFetches.Load() != 3 {
		t.Fatalf("expected 3 season fetches after TTL expiry, got %d", seasonFetches.Load())
	}
}

func TestOpenSubtitlesSearchRetriesOn401(t *testing.T) {
	var loginCalls atomic.Int32
	var searchCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			n := loginCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": "jwt-" + string('0'+n),
			})
		case "/subtitles":
			n := searchCalls.Add(1)
			if n == 1 {
				if r.Header.Get("Authorization") != "Bearer jwt-1" {
					t.Errorf("expected initial token Bearer jwt-1, got %q", r.Header.Get("Authorization"))
				}
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") != "Bearer jwt-2" {
				t.Errorf("expected refreshed token Bearer jwt-2, got %q", r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id": "sub-99",
						"attributes": map[string]any{
							"language": "en",
							"release":  "Movie.2024.1080p.WEB-DL",
							"files":    []map[string]any{{"file_id": 99, "file_name": "movie.srt"}},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	prov := NewOpenSubtitlesProvider(OpenSubtitlesSettings{
		BaseURL:  srv.URL,
		APIKey:   "key",
		Username: "user",
		Password: "secret",
	}, srv.Client())

	ctx := context.Background()
	// Prime cached token (jwt-1).
	if err := prov.Test(ctx); err != nil {
		t.Fatalf("initial Test: %v", err)
	}
	if loginCalls.Load() != 1 {
		t.Fatalf("expected 1 login call, got %d", loginCalls.Load())
	}

	// Search receives 401 with jwt-1, refreshes to jwt-2, and succeeds on retry.
	cands, err := prov.Search(ctx, SearchTarget{
		MediaType: domain.MediaTypeMovie,
		Title:     "Movie",
		IMDbID:    "tt1234567",
	}, []LanguageItem{{Code2: "en"}})
	if err != nil {
		t.Fatalf("Search failed after 401 retry: %v", err)
	}
	if len(cands) != 1 || cands[0].FileID != 99 {
		t.Fatalf("unexpected candidates: %+v", cands)
	}
	if loginCalls.Load() != 2 || searchCalls.Load() != 2 {
		t.Fatalf("expected 2 login calls and 2 search calls, got login=%d search=%d", loginCalls.Load(), searchCalls.Load())
	}
}

func TestGestdownDownloadRejectsWhitespaceOnlyID(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/subtitles/download/gd-42" {
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nTrimmed OK\n")
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	prov := NewGestdownProvider(GestdownSettings{BaseURL: srv.URL}, srv.Client())
	ctx := context.Background()

	_, err := prov.Download(ctx, Candidate{ID: "   \t\n  ", DownloadURL: "   "})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for whitespace-only ID, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for whitespace-only ID, got %d", hits.Load())
	}

	body, err := prov.Download(ctx, Candidate{ID: "  gd-42  ", DownloadURL: ""})
	if err != nil {
		t.Fatalf("Download trimmed ID failed: %v", err)
	}
	if !strings.Contains(string(body), "Trimmed OK") {
		t.Fatalf("unexpected download body: %q", string(body))
	}
}

func TestIsSameOriginDefaultPorts(t *testing.T) {
	cases := []struct {
		name string
		a    string
		b    string
		want bool
	}{
		{name: "https implicit vs explicit 443", a: "https://api.gestdown.info/a", b: "https://api.gestdown.info:443/b", want: true},
		{name: "https explicit 443 vs implicit", a: "https://api.gestdown.info:443/a", b: "https://api.gestdown.info/b", want: true},
		{name: "http implicit vs explicit 80", a: "http://api.gestdown.info/a", b: "http://api.gestdown.info:80/b", want: true},
		{name: "http explicit 80 vs implicit", a: "http://api.gestdown.info:80/a", b: "http://api.gestdown.info/b", want: true},
		{name: "case insensitive with explicit default port", a: "HTTPS://API.GESTDOWN.INFO:443/a", b: "https://api.gestdown.info/b", want: true},
		{name: "ipv6 canonical host and default port", a: "https://[::1]/a", b: "https://[0:0::1]:443/b", want: true},
		{name: "https default vs non-default port", a: "https://api.gestdown.info/a", b: "https://api.gestdown.info:8443/b", want: false},
		{name: "http default vs non-default port", a: "http://api.gestdown.info/a", b: "http://api.gestdown.info:8080/b", want: false},
		{name: "https implicit vs explicit 80", a: "https://api.gestdown.info/a", b: "https://api.gestdown.info:80/b", want: false},
		{name: "http implicit vs explicit 443", a: "http://api.gestdown.info/a", b: "http://api.gestdown.info:443/b", want: false},
		{name: "scheme mismatch with default ports", a: "http://api.gestdown.info:80/a", b: "https://api.gestdown.info:443/b", want: false},
		{name: "mismatched non-default ports", a: "https://api.gestdown.info:8443/a", b: "https://api.gestdown.info:9443/b", want: false},
		{name: "matching non-default ports", a: "https://api.gestdown.info:8443/a", b: "https://api.gestdown.info:8443/b", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ua, err := url.Parse(tc.a)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.a, err)
			}
			ub, err := url.Parse(tc.b)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.b, err)
			}
			if got := isSameOrigin(ua, ub); got != tc.want {
				t.Fatalf("isSameOrigin(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}

	resolved, _, err := resolveSameOriginDownloadURL("https://api.gestdown.info", "https://api.gestdown.info:443/subtitles/download/1")
	if err != nil {
		t.Fatalf("expected explicit :443 same-origin download to succeed, got %v", err)
	}
	if resolved != "https://api.gestdown.info:443/subtitles/download/1" {
		t.Fatalf("unexpected resolved URL: %q", resolved)
	}
	if _, _, err := resolveSameOriginDownloadURL("https://api.gestdown.info", "https://api.gestdown.info:8443/subtitles/download/1"); !errors.Is(err, ErrInvalidDownloadURL) {
		t.Fatalf("expected ErrInvalidDownloadURL for non-default port mismatch, got %v", err)
	}
}

func TestOpenSubtitlesCoalescesConcurrent401TokenRefreshes(t *testing.T) {
	const workers = 8
	var loginCalls atomic.Int32
	var unauthorizedSeen atomic.Int32
	allUnauthorized := make(chan struct{})
	var closeUnauthorizedOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			n := loginCalls.Add(1)
			if n >= 2 {
				select {
				case <-allUnauthorized:
				case <-time.After(2 * time.Second):
				}
				// Hold briefly so concurrent callers definitely overlap in refreshToken.
				time.Sleep(25 * time.Millisecond)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": "jwt-" + string('0'+n),
			})
		case "/subtitles":
			auth := r.Header.Get("Authorization")
			if auth == "Bearer jwt-1" {
				if unauthorizedSeen.Add(1) == workers {
					closeUnauthorizedOnce.Do(func() { close(allUnauthorized) })
				}
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if auth != "Bearer jwt-2" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id": "sub-99",
						"attributes": map[string]any{
							"language": "en",
							"release":  "Movie.2024.1080p.WEB-DL",
							"files":    []map[string]any{{"file_id": 99, "file_name": "movie.srt"}},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	prov := NewOpenSubtitlesProvider(OpenSubtitlesSettings{
		BaseURL:  srv.URL,
		APIKey:   "key",
		Username: "user",
		Password: "secret",
	}, srv.Client())

	ctx := context.Background()
	if err := prov.Test(ctx); err != nil {
		t.Fatalf("initial Test: %v", err)
	}
	if loginCalls.Load() != 1 {
		t.Fatalf("expected 1 initial login call, got %d", loginCalls.Load())
	}

	errs := make([]error, workers)
	counts := make([]int, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cands, err := prov.Search(ctx, SearchTarget{
				MediaType: domain.MediaTypeMovie,
				Title:     "Movie",
				IMDbID:    "tt1234567",
			}, []LanguageItem{{Code2: "en"}})
			errs[idx] = err
			counts[idx] = len(cands)
		}(i)
	}
	wg.Wait()

	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if counts[i] != 1 {
			t.Fatalf("worker %d got %d candidates, want 1", i, counts[i])
		}
	}
	if loginCalls.Load() != 2 {
		t.Fatalf("expected exactly 2 total login calls (1 initial + 1 coalesced refresh), got %d", loginCalls.Load())
	}

	// A latecomer reporting the already-replaced jwt-1 reuses jwt-2 without triggering another login.
	reused, err := prov.refreshToken(ctx, "jwt-1")
	if err != nil {
		t.Fatalf("latecomer refreshToken failed: %v", err)
	}
	if reused != "jwt-2" {
		t.Fatalf("expected reused token jwt-2, got %q", reused)
	}
	if loginCalls.Load() != 2 {
		t.Fatalf("expected no extra login call for already-replaced token, got %d", loginCalls.Load())
	}
}

func TestScanVideoSubtitlesSkipsDanglingSymlinks(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "Movie (2024).mkv")
	if err := os.WriteFile(video, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}

	danglingSub := filepath.Join(dir, "Movie (2024).en.srt")
	if err := os.Symlink(filepath.Join(dir, "missing-target.srt"), danglingSub); err != nil {
		t.Fatal(err)
	}

	subDirTarget := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDirTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	dirSymlinkSub := filepath.Join(dir, "Movie (2024).de.srt")
	if err := os.Symlink(subDirTarget, dirSymlinkSub); err != nil {
		t.Fatal(err)
	}

	realTarget := filepath.Join(dir, "real-fr.txt")
	if err := os.WriteFile(realTarget, []byte("1\n00:00:01,000 --> 00:00:02,000\nBonjour\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	validSymlinkSub := filepath.Join(dir, "Movie (2024).fr.srt")
	if err := os.Symlink(realTarget, validSymlinkSub); err != nil {
		t.Fatal(err)
	}

	subs := ScanVideoSubtitles(video, nil, DefaultSettings())
	if len(subs) != 1 || subs[0].Language != "fr" {
		t.Fatalf("expected only working symlink (fr) to be discovered, got %+v", subs)
	}

	prof := Profile{
		Name: "EN+FR",
		Items: []LanguageItem{
			{Code2: "en"},
			{Code2: "fr"},
		},
	}
	missing := ComputeMissingLanguages(prof, subs)
	if len(missing) != 1 || missing[0].Code2 != "en" {
		t.Fatalf("expected dangling .en.srt not to satisfy English profile, got missing=%+v", missing)
	}
}

func TestSidecarOwnershipPrefersLongerSiblingVideoStem(t *testing.T) {
	dir := t.TempDir()
	filmVideo := filepath.Join(dir, "Film.mkv")
	extendedVideo := filepath.Join(dir, "Film.Extended.mkv")
	filmEnSub := filepath.Join(dir, "Film.en.srt")
	extendedEnSub := filepath.Join(dir, "Film.Extended.en.srt")
	extendedFrSub := filepath.Join(dir, "Film.Extended.fr.forced.srt")

	for _, f := range []string{filmVideo, extendedVideo, filmEnSub, extendedEnSub, extendedFrSub} {
		if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	filmSubs := ScanVideoSubtitles(filmVideo, nil, DefaultSettings())
	if len(filmSubs) != 1 || filmSubs[0].Path != filmEnSub {
		t.Fatalf("expected Film.mkv to own only Film.en.srt, got %+v", filmSubs)
	}

	extendedSubs := ScanVideoSubtitles(extendedVideo, nil, DefaultSettings())
	if len(extendedSubs) != 2 {
		t.Fatalf("expected Film.Extended.mkv to own 2 sidecars, got %+v", extendedSubs)
	}

	if err := checkSidecarDeletion(filmVideo, extendedEnSub); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath deleting longer sibling's sidecar, got %v", err)
	}
	if _, err := os.Stat(extendedEnSub); err != nil {
		t.Fatalf("Film.Extended.en.srt should still exist: %v", err)
	}
}

func TestSidecarChangesRefuseAUnixSocket(t *testing.T) {
	shortDir, err := os.MkdirTemp("", "subsock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })

	video := filepath.Join(shortDir, "Film.mkv")
	if err := os.WriteFile(video, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}

	sockSub := filepath.Join(shortDir, "Film.en.srt")
	ln, err := net.Listen("unix", sockSub)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	defer func() { _ = ln.Close() }()

	if subs := ScanVideoSubtitles(video, nil, DefaultSettings()); len(subs) != 0 {
		t.Fatalf("expected Unix socket not to be counted as subtitle, got %+v", subs)
	}
	if err := checkSidecarDeletion(video, sockSub); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath deleting Unix socket, got %v", err)
	}
	if err := newSidecarWriter(t, shortDir)(sockSub, []byte("1\n00:00:01,000 --> 00:00:02,000\nOverwrite\n")); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath overwriting Unix socket, got %v", err)
	}
	if fi, err := os.Lstat(sockSub); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("expected Unix socket to remain untouched, fi=%v err=%v", fi, err)
	}
	entries, err := os.ReadDir(shortDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), fsjournal.TempFileSuffix) {
			t.Fatalf("unexpected leftover temp file %q after rejected write", entry.Name())
		}
	}
}

func TestSidecarWritesProtectSpecialFilesAndReplaceARegularSubtitle(t *testing.T) {
	dir := libraryDir(t)
	write := newSidecarWriter(t, dir)

	// Named pipe (FIFO) must not be overwritten.
	fifoSub := filepath.Join(dir, "Film.en.srt")
	if err := syscall.Mkfifo(fifoSub, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if err := write(fifoSub, []byte("payload")); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath for FIFO, got %v", err)
	}
	if fi, err := os.Lstat(fifoSub); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("expected FIFO to remain untouched, fi=%v err=%v", fi, err)
	}

	// Symlink must not be replaced.
	targetFile := filepath.Join(dir, "real.srt")
	if err := os.WriteFile(targetFile, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkSub := filepath.Join(dir, "Film.fr.srt")
	if err := os.Symlink(targetFile, linkSub); err != nil {
		t.Fatal(err)
	}
	if err := write(linkSub, []byte("replaced")); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath for symlink, got %v", err)
	}
	if fi, err := os.Lstat(linkSub); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected symlink to remain untouched, fi=%v err=%v", fi, err)
	}
	if got, err := os.ReadFile(targetFile); err != nil || string(got) != "original" {
		t.Fatalf("expected symlink target unchanged, got %q err=%v", string(got), err)
	}

	// Non-ENOENT stat error (parent component is a regular file) must fail with a stat error, not ErrInvalidSubtitlePath.
	notADir := filepath.Join(dir, "regular-file")
	if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := write(filepath.Join(notADir, "Film.en.srt"), []byte("payload")); err == nil || errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected non-ErrInvalidSubtitlePath stat error for ENOTDIR parent, got %v", err)
	}

	// Writing a new subtitle and replacing a regular one both succeed, and
	// leave neither a temp file nor the old subtitle behind.
	freshSub := filepath.Join(dir, "Film.de.srt")
	if err := write(freshSub, []byte("first")); err != nil {
		t.Fatalf("write fresh path: %v", err)
	}
	if err := write(freshSub, []byte("second")); err != nil {
		t.Fatalf("overwrite regular file: %v", err)
	}
	if got, err := os.ReadFile(freshSub); err != nil || string(got) != "second" {
		t.Fatalf("expected updated regular subtitle content, got %q err=%v", string(got), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"Film.de.srt", "Film.fr.srt", "Film.en.srt", "real.srt", "regular-file"}; !sameNames(names, want) {
		t.Fatalf("folder holds %v; want %v", names, want)
	}
}

// newSidecarWriter returns a write of a subtitle below dir made the way a
// download makes it: one journal group of movie 1 over dir as the root
// folder.
func newSidecarWriter(t *testing.T, dir string) func(dest string, content []byte) error {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	addRootFolders(t, st, dir)
	svc := NewService(st, nil, nil, nil)
	return func(dest string, content []byte) error {
		lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(1))
		if err != nil {
			return err
		}
		defer lock.Unlock()
		return svc.writeSidecar(ctx, lock, dest, content, nil)
	}
}

func sameNames(got, want []string) bool {
	got, want = slices.Clone(got), slices.Clone(want)
	slices.Sort(got)
	slices.Sort(want)
	return slices.Equal(got, want)
}

func TestDownloadForMovieRejectsSiblingOwnedDestination(t *testing.T) {
	dir := libraryDir(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	addRootFolders(t, st, filepath.Join(dir, "movies"))
	defer func() { _ = st.Close() }()

	var downloadHits atomic.Int32
	var srvURL string
	mockOS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/subtitles":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id": "os-en",
						"attributes": map[string]any{
							"language":        "en",
							"release":         "Film.2024.1080p.WEB-DL-FLUX",
							"moviehash_match": true,
							"files":           []map[string]any{{"file_id": 201, "file_name": "film.en.srt"}},
						},
					},
				},
			})
		case "/download":
			downloadHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"link": srvURL + "/dl/sub.srt"})
		case "/dl/sub.srt":
			_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nDownloaded subtitle\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockOS.Close()
	srvURL = mockOS.URL

	svc := NewService(st, mockOS.Client(), nil, nil)
	if err := svc.SeedDefaults(ctx); err != nil {
		t.Fatalf("SeedDefaults: %v", err)
	}
	osCfgJSON, _ := json.Marshal(OpenSubtitlesSettings{
		BaseURL:  mockOS.URL,
		APIKey:   "key",
		Username: "u",
		Password: "p",
		UseHash:  true,
	})
	if _, err := svc.UpdateProvider(ctx, ProviderKindOpenSubtitles, true, 1, osCfgJSON); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}
	_, _ = svc.UpdateProvider(ctx, ProviderKindGestdown, false, 2, json.RawMessage(`{}`))
	_, _ = svc.UpdateProvider(ctx, ProviderKindTVSubtitles, false, 3, json.RawMessage(`{}`))

	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD", UpgradeAllowed: 1, Cutoff: 4, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	movieDir := filepath.Join(dir, "movies", "Film")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	filmVideo := filepath.Join(movieDir, "Film.mkv")
	siblingVideo := filepath.Join(movieDir, "Film.en.mkv")
	siblingSub := filepath.Join(movieDir, "Film.en.srt")
	const siblingSubBody = "1\n00:00:01,000 --> 00:00:02,000\nSibling subtitle\n"

	if err := os.WriteFile(filmVideo, make([]byte, 128*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(siblingVideo, []byte("sibling video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(siblingSub, []byte(siblingSubBody), 0o644); err != nil {
		t.Fatal(err)
	}

	movie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 3, ImdbID: "tt0000003", Title: "Film", OriginalTitle: "Film", SortTitle: "film", CleanTitle: "film",
		Year: 2024, Status: "released", MinimumAvailability: "released", Monitored: 1,
		Path: movieDir, RootFolderPath: filepath.Join(dir, "movies"), QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`, AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	if _, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: "Film.mkv", Path: filmVideo, Size: 128 * 1024,
		DateAdded: time.Now().UTC().Format(time.RFC3339), SceneName: "Film.2024.1080p.WEB-DL-FLUX", ReleaseGroup: "FLUX",
		QualityJson: `{"quality":{"id":3,"name":"WEBDL-1080p","source":"webdl","resolution":1080}}`, LanguagesJson: `[]`,
	}); err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// Verify Film.en.srt is owned by Film.en.mkv, leaving English missing for Film.mkv.
	if subs := ScanVideoSubtitles(filmVideo, nil, DefaultSettings()); len(subs) != 0 {
		t.Fatalf("expected Film.mkv to have 0 subtitles, got %+v", subs)
	}
	if subs := ScanVideoSubtitles(siblingVideo, nil, DefaultSettings()); len(subs) != 1 || subs[0].Path != siblingSub {
		t.Fatalf("expected Film.en.mkv to own Film.en.srt, got %+v", subs)
	}

	// Manual download of English for Film.mkv would target Film.en.srt (owned by Film.en.mkv):
	// must be rejected before calling the provider and without modifying Film.en.srt.
	_, err = svc.DownloadForMovie(ctx, movie.ID, Candidate{
		ID:       "201",
		Provider: string(ProviderKindOpenSubtitles),
		Language: "en",
		FileID:   201,
	})
	if !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath for sibling-owned destination, got %v", err)
	}
	if downloadHits.Load() != 0 {
		t.Fatalf("expected 0 provider download calls, got %d", downloadHits.Load())
	}
	if got, err := os.ReadFile(siblingSub); err != nil || string(got) != siblingSubBody {
		t.Fatalf("expected Film.en.srt to remain unchanged, got %q err=%v", string(got), err)
	}

	// Auto-search must also reject Film.en.srt without calling /download or touching Film.en.srt.
	autoRes, err := svc.AutoSearchMovie(ctx, movie.ID)
	if err != nil {
		t.Fatalf("AutoSearchMovie unexpected fatal error: %v", err)
	}
	if len(autoRes.Downloaded) != 0 || len(autoRes.Errors) != 1 {
		t.Fatalf("expected auto-search to reject ambiguous destination cleanly, got %+v", autoRes)
	}
	if downloadHits.Load() != 0 {
		t.Fatalf("expected 0 provider download calls during auto-search, got %d", downloadHits.Load())
	}
	if got, err := os.ReadFile(siblingSub); err != nil || string(got) != siblingSubBody {
		t.Fatalf("expected Film.en.srt unchanged after auto-search, got %q err=%v", string(got), err)
	}

	// A non-colliding language (French -> Film.fr.srt) is still downloadable for Film.mkv.
	frSub, err := svc.DownloadForMovie(ctx, movie.ID, Candidate{
		ID:       "202",
		Provider: string(ProviderKindOpenSubtitles),
		Language: "fr",
		FileID:   202,
	})
	if err != nil {
		t.Fatalf("expected non-colliding French download to succeed, got %v", err)
	}
	if filepath.Base(frSub.Path) != "Film.fr.srt" || downloadHits.Load() != 1 {
		t.Fatalf("unexpected French download result: sub=%+v hits=%d", frSub, downloadHits.Load())
	}
}

func TestScoreCandidateCapsSubtotalBeforeFlagPenalties(t *testing.T) {
	target := SearchTarget{
		MediaType:    domain.MediaTypeMovie,
		Title:        "Dune",
		SceneName:    "Dune.2021.1080p.WEB-DL.DDP5.1.H264-FLUX",
		ReleaseGroup: "FLUX",
		Source:       "webdl",
		Resolution:   "1080p",
		VideoCodec:   "H264",
		AudioCodec:   "DDP5.1",
	}

	sortCandidates := func(cands []Candidate) {
		slices.SortFunc(cands, func(a, b Candidate) int {
			if c := cmp.Compare(b.Score, a.Score); c != 0 {
				return c
			}
			if a.HashMatched != b.HashMatched {
				if a.HashMatched {
					return -1
				}
				return 1
			}
			return strings.Compare(a.ID, b.ID)
		})
	}

	cases := []struct {
		name      string
		desired   LanguageItem
		candHI    bool
		candForce bool
		wantScore int
	}{
		{
			name:      "unwanted HI mismatch",
			desired:   LanguageItem{Code2: "en", Forced: false, HI: false},
			candHI:    true,
			candForce: false,
			wantScore: 90,
		},
		{
			name:      "unwanted forced mismatch with HI match bonus",
			desired:   LanguageItem{Code2: "en", Forced: false, HI: false},
			candHI:    false,
			candForce: true,
			wantScore: 70,
		},
		{
			name:      "unwanted HI mismatch with forced match bonus",
			desired:   LanguageItem{Code2: "en", Forced: true, HI: false},
			candHI:    true,
			candForce: true,
			wantScore: 90,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hashCand := Candidate{
				ID:          "hash-cand",
				Language:    "en",
				HashMatched: true,
				HI:          tc.candHI,
				Forced:      tc.candForce,
			}
			releaseCand := Candidate{
				ID:          "release-cand",
				Language:    "en",
				HashMatched: false,
				HI:          tc.candHI,
				Forced:      tc.candForce,
				ReleaseInfo: "Dune.2021.1080p.WEB-DL.DDP5.1.H264-FLUX",
			}

			ScoreCandidate(target, tc.desired, &hashCand)
			ScoreCandidate(target, tc.desired, &releaseCand)

			if hashCand.Score != tc.wantScore {
				t.Fatalf("expected hash score %d, got %d", tc.wantScore, hashCand.Score)
			}
			if releaseCand.Score != tc.wantScore {
				t.Fatalf("expected full-release score %d (capped before penalty), got %d", tc.wantScore, releaseCand.Score)
			}

			ranked := []Candidate{releaseCand, hashCand}
			sortCandidates(ranked)
			if ranked[0].ID != "hash-cand" {
				t.Fatalf("expected hash match to outrank release match with identical flags, got %+v", ranked)
			}
		})
	}

	// Partial release match below maxScore still retains HI (+2) and Forced (+5) match bonuses.
	partial := Candidate{
		ID:          "partial",
		Language:    "en",
		ReleaseInfo: "Dune.2021.720p-FLUX",
		HI:          true,
		Forced:      true,
	}
	ScoreCandidate(target, LanguageItem{Code2: "en", Forced: true, HI: true}, &partial)
	// 40 (title) + 20 (release_group) + 2 (HI) + 5 (forced) = 67
	if partial.Score != 67 {
		t.Fatalf("expected partial release with HI+forced match to score 67, got %d", partial.Score)
	}
}

func TestTVSubtitlesSeason404CooldownAndErrorNotCached(t *testing.T) {
	var season3Fetches atomic.Int32
	var season4Fetches atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search1.php":
			_, _ = io.WriteString(w, `<ul><li><a href="/tvshow-312.html">Severance (2022)</a></li></ul>`)
		case "/tvshow-312-3.html":
			if season3Fetches.Add(1) == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, `<table><tr><td>3x01</td><td><a href="episode-9301.html">Ep 1</a></td></tr></table>`)
		case "/tvshow-312-4.html":
			if season4Fetches.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(w, `<table><tr><td>4x01</td><td><a href="episode-9401.html">Ep 1</a></td></tr></table>`)
		case "/episode-9301.html":
			_, _ = io.WriteString(w, `<a href="/subtitle-3001.html"><div><h5><img src="images/flags/en.gif"/> S03E01</h5></div></a>`)
		case "/episode-9401.html":
			_, _ = io.WriteString(w, `<a href="/subtitle-4001.html"><div><h5><img src="images/flags/en.gif"/> S04E01</h5></div></a>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	prov := NewTVSubtitlesProvider(TVSubtitlesSettings{BaseURL: srv.URL}, srv.Client())
	prov.now = func() time.Time { return now }

	ctx := context.Background()
	langs := []LanguageItem{{Code2: "en"}}

	s3Target := SearchTarget{
		MediaType: domain.MediaTypeSeries, SeriesTitle: "Severance", Year: 2022, SeasonNumber: 3, EpisodeNumber: 1,
	}
	cands, err := prov.Search(ctx, s3Target, langs)
	if err != nil || len(cands) != 0 {
		t.Fatalf("s3 initial 404 search: cands=%+v err=%v", cands, err)
	}
	if season3Fetches.Load() != 1 {
		t.Fatalf("expected 1 season3 fetch, got %d", season3Fetches.Load())
	}

	// Within the 5-minute miss cooldown, a second search makes no season request.
	now = now.Add(2 * time.Minute)
	cands, err = prov.Search(ctx, s3Target, langs)
	if err != nil || len(cands) != 0 {
		t.Fatalf("s3 search during cooldown: cands=%+v err=%v", cands, err)
	}
	if season3Fetches.Load() != 1 {
		t.Fatalf("expected 404 season miss to stay cached during cooldown, got %d fetches", season3Fetches.Load())
	}

	// After the cooldown expires, a later search refreshes the season page.
	now = now.Add(4 * time.Minute)
	cands, err = prov.Search(ctx, s3Target, langs)
	if err != nil || len(cands) != 1 || cands[0].ID != "3001" {
		t.Fatalf("s3 search after cooldown: cands=%+v err=%v", cands, err)
	}
	if season3Fetches.Load() != 2 {
		t.Fatalf("expected 2 season3 fetches after cooldown expiry, got %d", season3Fetches.Load())
	}

	// Transient 500 errors remain uncached and retry immediately on the next search.
	s4Target := SearchTarget{
		MediaType: domain.MediaTypeSeries, SeriesTitle: "Severance", Year: 2022, SeasonNumber: 4, EpisodeNumber: 1,
	}
	if _, err := prov.Search(ctx, s4Target, langs); err == nil {
		t.Fatalf("expected error on transient 500 season response")
	}
	cands, err = prov.Search(ctx, s4Target, langs)
	if err != nil || len(cands) != 1 || cands[0].ID != "4001" {
		t.Fatalf("s4 immediate retry after 500: cands=%+v err=%v", cands, err)
	}
	if season4Fetches.Load() != 2 {
		t.Fatalf("expected 2 season4 fetches after transient error, got %d", season4Fetches.Load())
	}
}

func TestDownloadForMovieRejectsReplacedFileAndFollowsRelocatedFile(t *testing.T) {
	ctx := context.Background()
	dir := libraryDir(t)
	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	addRootFolders(t, st, filepath.Join(dir, "movies"), filepath.Join(dir, "movies-b"))
	t.Cleanup(func() { _ = st.Close() })

	var (
		blockMu      sync.Mutex
		dlEnteredCh  chan struct{}
		dlReleaseCh  chan struct{}
		downloadedSR = "1\n00:00:01,000 --> 00:00:02,000\nDownloaded English subtitle\n"
	)
	setBlock := func(entered, release chan struct{}) {
		blockMu.Lock()
		dlEnteredCh = entered
		dlReleaseCh = release
		blockMu.Unlock()
	}

	var srvURL string
	mockOS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/download":
			_ = json.NewEncoder(w).Encode(map[string]any{"link": srvURL + "/dl/sub.srt"})
		case "/dl/sub.srt":
			blockMu.Lock()
			entered := dlEnteredCh
			release := dlReleaseCh
			blockMu.Unlock()
			if entered != nil {
				close(entered)
			}
			if release != nil {
				<-release
			}
			_, _ = io.WriteString(w, downloadedSR)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(mockOS.Close)
	srvURL = mockOS.URL

	svc := NewService(st, mockOS.Client(), nil, nil)
	if err := svc.SeedDefaults(ctx); err != nil {
		t.Fatalf("SeedDefaults: %v", err)
	}
	osCfgJSON, _ := json.Marshal(OpenSubtitlesSettings{
		BaseURL:  mockOS.URL,
		APIKey:   "key",
		Username: "u",
		Password: "p",
	})
	if _, err := svc.UpdateProvider(ctx, ProviderKindOpenSubtitles, true, 1, osCfgJSON); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}

	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD", UpgradeAllowed: 1, Cutoff: 4, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	// Subcase 1: Movie file is replaced (new movie_files row ID) during a blocked provider download.
	// Download must fail with ErrStaleMediaFile without overwriting an existing sidecar on the replacement release.
	dir1 := filepath.Join(dir, "movies", "UpgradeFilm")
	if err := os.MkdirAll(dir1, 0o755); err != nil {
		t.Fatal(err)
	}
	oldVideo := filepath.Join(dir1, "UpgradeFilm.1080p.mkv")
	newVideo := filepath.Join(dir1, "UpgradeFilm.2160p.mkv")
	newExistingSub := filepath.Join(dir1, "UpgradeFilm.2160p.en.srt")
	const existingNewSubBody = "1\n00:00:01,000 --> 00:00:02,000\nExisting 2160p subtitle\n"
	if err := os.WriteFile(oldVideo, []byte("old-1080p"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newVideo, []byte("new-2160p"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newExistingSub, []byte(existingNewSubBody), 0o644); err != nil {
		t.Fatal(err)
	}

	movie1, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 7001, ImdbID: "tt0007001", Title: "UpgradeFilm", OriginalTitle: "UpgradeFilm", SortTitle: "upgradefilm", CleanTitle: "upgradefilm",
		Year: 2024, Status: "released", MinimumAvailability: "released", Monitored: 1,
		Path: dir1, RootFolderPath: filepath.Join(dir, "movies"), QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`, AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateMovie 1: %v", err)
	}
	oldMF, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie1.ID, RelativePath: "UpgradeFilm.1080p.mkv", Path: oldVideo, Size: 9,
		DateAdded: time.Now().UTC().Format(time.RFC3339), QualityJson: `{}`, LanguagesJson: `[]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile old: %v", err)
	}

	entered1 := make(chan struct{})
	release1 := make(chan struct{})
	var release1Once sync.Once
	unlock1 := func() { release1Once.Do(func() { close(release1) }) }
	t.Cleanup(unlock1)
	setBlock(entered1, release1)

	errCh1 := make(chan error, 1)
	go func() {
		_, derr := svc.DownloadForMovie(ctx, movie1.ID, Candidate{
			ID:       "301",
			Provider: string(ProviderKindOpenSubtitles),
			Language: "en",
			FileID:   301,
		})
		errCh1 <- derr
	}()

	select {
	case <-entered1:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for provider download to block")
	}

	// Simulate an importer upgrade replacing the movie_files row with a new ID.
	if err := st.WriteQueries().DeleteMovieFile(ctx, oldMF.ID); err != nil {
		t.Fatalf("DeleteMovieFile old: %v", err)
	}
	if _, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie1.ID, RelativePath: "UpgradeFilm.2160p.mkv", Path: newVideo, Size: 9,
		DateAdded: time.Now().UTC().Format(time.RFC3339), QualityJson: `{}`, LanguagesJson: `[]`,
	}); err != nil {
		t.Fatalf("CreateMovieFile replacement: %v", err)
	}
	unlock1()

	select {
	case derr := <-errCh1:
		if !errors.Is(derr, ErrStaleMediaFile) {
			t.Fatalf("DownloadForMovie after replacement err = %v, want ErrStaleMediaFile", derr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for replacement download result")
	}
	if got, err := os.ReadFile(newExistingSub); err != nil || string(got) != existingNewSubBody {
		t.Fatalf("replacement release sidecar was modified: got %q err=%v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(dir1, "UpgradeFilm.1080p.en.srt")); !os.IsNotExist(err) {
		t.Fatalf("unexpected sidecar written beside old release, stat err=%v", err)
	}

	t.Run("different-sized replacement before rescan", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		unblock := func() { once.Do(func() { close(release) }) }
		defer unblock()
		setBlock(entered, release)
		errorCh := make(chan error, 1)
		go func() {
			_, err := svc.DownloadForMovie(ctx, movie1.ID, Candidate{
				ID: "302", Provider: string(ProviderKindOpenSubtitles), Language: "en", FileID: 302,
			})
			errorCh <- err
		}()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for provider download")
		}
		if err := os.WriteFile(newVideo, []byte("different-sized video not yet rescanned"), 0o644); err != nil {
			t.Fatal(err)
		}
		unblock()
		select {
		case err := <-errorCh:
			if !errors.Is(err, ErrStaleMediaFile) {
				t.Fatalf("download after unscanned replacement: %v, want ErrStaleMediaFile", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stale download result")
		}
		if got, err := os.ReadFile(newExistingSub); err != nil || string(got) != existingNewSubBody {
			t.Fatalf("existing sidecar changed: %q, %v", got, err)
		}
	})

	// Subcase 2: Same movie file (unchanged movie_files row ID) is relocated to a new directory during download.
	// Download must follow the relocated path and write the sidecar beside the moved video.
	dirOld := filepath.Join(dir, "movies-a", "MovedFilm")
	dirNew := filepath.Join(dir, "movies-b", "MovedFilm")
	if err := os.MkdirAll(dirOld, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dirNew), 0o755); err != nil {
		t.Fatal(err)
	}
	oldMovedVideo := filepath.Join(dirOld, "MovedFilm.mkv")
	newMovedVideo := filepath.Join(dirNew, "MovedFilm.mkv")
	if err := os.WriteFile(oldMovedVideo, []byte("moved-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	movie2, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 7002, ImdbID: "tt0007002", Title: "MovedFilm", OriginalTitle: "MovedFilm", SortTitle: "movedfilm", CleanTitle: "movedfilm",
		Year: 2024, Status: "released", MinimumAvailability: "released", Monitored: 1,
		Path: dirOld, RootFolderPath: filepath.Join(dir, "movies-a"), QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`, AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateMovie 2: %v", err)
	}
	mf2, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie2.ID, RelativePath: "MovedFilm.mkv", Path: oldMovedVideo, Size: 11,
		DateAdded: time.Now().UTC().Format(time.RFC3339), QualityJson: `{}`, LanguagesJson: `[]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile 2: %v", err)
	}

	entered2 := make(chan struct{})
	release2 := make(chan struct{})
	var release2Once sync.Once
	unlock2 := func() { release2Once.Do(func() { close(release2) }) }
	t.Cleanup(unlock2)
	setBlock(entered2, release2)

	type subResult struct {
		sub DiskSubtitle
		err error
	}
	resCh2 := make(chan subResult, 1)
	go func() {
		sub, derr := svc.DownloadForMovie(ctx, movie2.ID, Candidate{
			ID:       "302",
			Provider: string(ProviderKindOpenSubtitles),
			Language: "en",
			FileID:   302,
		})
		resCh2 <- subResult{sub: sub, err: derr}
	}()

	select {
	case <-entered2:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second provider download to block")
	}

	// Relocate the directory on disk and update movie + movie_files paths while preserving mf2.ID.
	if err := os.Rename(dirOld, dirNew); err != nil {
		t.Fatalf("rename dirOld -> dirNew: %v", err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE movies SET path = ?, root_folder_path = ? WHERE id = ?`, dirNew, filepath.Join(dir, "movies-b"), movie2.ID); err != nil {
		t.Fatalf("update movie2 path: %v", err)
	}
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE movie_files SET path = ? WHERE id = ?`, newMovedVideo, mf2.ID); err != nil {
		t.Fatalf("update mf2 path: %v", err)
	}
	unlock2()

	select {
	case res := <-resCh2:
		if res.err != nil {
			t.Fatalf("DownloadForMovie after relocation failed: %v", res.err)
		}
		wantSub := filepath.Join(dirNew, "MovedFilm.en.srt")
		if res.sub.Path != wantSub {
			t.Fatalf("relocated subtitle path = %q, want %q", res.sub.Path, wantSub)
		}
		if got, err := os.ReadFile(wantSub); err != nil || strings.TrimSpace(string(got)) != strings.TrimSpace(downloadedSR) {
			t.Fatalf("relocated subtitle contents = %q err=%v", string(got), err)
		}
		var recorded string
		if err := st.WriterDB().QueryRowContext(ctx, `SELECT subtitle_path FROM subtitle_history WHERE movie_id = ? AND action = 'downloaded'`, movie2.ID).Scan(&recorded); err != nil || recorded != wantSub {
			t.Fatalf("recorded subtitle path = %q, %v; want %q", recorded, err, wantSub)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for relocated download result")
	}

	for _, tc := range []struct {
		name   string
		change func() error
		want   error
	}{
		{
			name: "rescan after in-place replacement",
			change: func() error {
				payload := []byte("different-size video")
				if err := os.WriteFile(newMovedVideo, payload, 0o644); err != nil {
					return err
				}
				_, err := st.WriteQueries().UpdateMovieFile(ctx, sqlc.UpdateMovieFileParams{
					ID: mf2.ID, RelativePath: mf2.RelativePath, Path: newMovedVideo, Size: int64(len(payload)),
					QualityJson: mf2.QualityJson, LanguagesJson: mf2.LanguagesJson,
				})
				return err
			},
			want: ErrStaleMediaFile,
		},
		{
			name:   "directory removed while database row remains",
			change: func() error { return os.RemoveAll(dirNew) },
			want:   ErrNoMediaFile,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			t.Cleanup(unblock)
			setBlock(entered, release)
			errCh := make(chan error, 1)
			go func() {
				_, err := svc.DownloadForMovie(ctx, movie2.ID, Candidate{
					ID: "303", Provider: string(ProviderKindOpenSubtitles), Language: "en", FileID: 303,
				})
				errCh <- err
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out awaiting provider download")
			}
			if err := tc.change(); err != nil {
				t.Fatal(err)
			}
			unblock()
			select {
			case err := <-errCh:
				if !errors.Is(err, tc.want) {
					t.Fatalf("DownloadForMovie = %v, want %v", err, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out awaiting download result")
			}
			if tc.want == ErrNoMediaFile {
				if _, err := os.Stat(dirNew); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("removed video directory was recreated: %v", err)
				}
			}
		})
	}
}

func TestDownloadForMovieSingleLanguageNoSuffixKeepsSuffixForNonProfileLanguage(t *testing.T) {
	testMovieSubtitleSuffix(t, "profile")
}

func TestDownloadForMovieUsesFinalSettingsForSubtitleSuffix(t *testing.T) {
	testMovieSubtitleSuffix(t, "settings")
}

func TestDownloadForMovieOmitsSuffixForMatchingSingleLanguage(t *testing.T) {
	testMovieSubtitleSuffix(t, "")
}

func testMovieSubtitleSuffix(t *testing.T, change string) {
	t.Helper()
	ctx := context.Background()
	dir := libraryDir(t)
	st, err := store.Open(ctx, filepath.Join(dir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	addRootFolders(t, st, filepath.Join(dir, "movies"))
	t.Cleanup(func() { _ = st.Close() })

	dlEntered := make(chan struct{})
	dlRelease := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(dlRelease) }) }

	const enSRT = "1\n00:00:01,000 --> 00:00:02,000\nEnglish subtitle\n"
	const frUnsuffixedSRT = "1\n00:00:01,000 --> 00:00:02,000\nBonjour le monde\n"

	var srvURL string
	mockOS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/download":
			_ = json.NewEncoder(w).Encode(map[string]any{"link": srvURL + "/dl/en.srt"})
		case "/dl/en.srt":
			close(dlEntered)
			<-dlRelease
			_, _ = io.WriteString(w, enSRT)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(mockOS.Close)
	t.Cleanup(unlock)
	srvURL = mockOS.URL

	svc := NewService(st, mockOS.Client(), nil, nil)
	if err := svc.SeedDefaults(ctx); err != nil {
		t.Fatalf("SeedDefaults: %v", err)
	}
	cfg := DefaultSettings()
	cfg.SingleLanguageNoSuffix = true
	if _, err := svc.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	osCfgJSON, _ := json.Marshal(OpenSubtitlesSettings{
		BaseURL:  mockOS.URL,
		APIKey:   "key",
		Username: "u",
		Password: "p",
	})
	if _, err := svc.UpdateProvider(ctx, ProviderKindOpenSubtitles, true, 1, osCfgJSON); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}

	prof, err := svc.CreateProfile(ctx, Profile{
		Name: "EnOnly",
		Items: []LanguageItem{
			{Code2: "en"},
		},
	})
	if err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name: "HD", UpgradeAllowed: 1, Cutoff: 4, ItemsJson: `[]`, FormatItemsJson: `[]`, LanguageID: 1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieDir := filepath.Join(dir, "movies", "ProfileFilm")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	videoPath := filepath.Join(movieDir, "ProfileFilm.mkv")
	unsuffixedSub := filepath.Join(movieDir, "ProfileFilm.srt")
	if err := os.WriteFile(videoPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unsuffixedSub, []byte(frUnsuffixedSRT), 0o644); err != nil {
		t.Fatal(err)
	}

	movie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 7003, ImdbID: "tt0007003", Title: "ProfileFilm", OriginalTitle: "ProfileFilm", SortTitle: "profilefilm", CleanTitle: "profilefilm",
		Year: 2024, Status: "released", MinimumAvailability: "released", Monitored: 1,
		Path: movieDir, RootFolderPath: filepath.Join(dir, "movies"), QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: `[]`, RatingsJson: `{}`, ImagesJson: `[]`, AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	if change == "settings" {
		cfg.DefaultMovieProfileID = prof.ID
		if _, err := svc.SaveSettings(ctx, cfg); err != nil {
			t.Fatal(err)
		}
	} else if err := svc.SetMovieProfile(ctx, movie.ID, prof.ID); err != nil {
		t.Fatalf("SetMovieProfile: %v", err)
	}
	if _, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: "ProfileFilm.mkv", Path: videoPath, Size: 5,
		DateAdded: time.Now().UTC().Format(time.RFC3339), QualityJson: `{}`, LanguagesJson: `[]`,
	}); err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	type dlRes struct {
		sub DiskSubtitle
		err error
	}
	resCh := make(chan dlRes, 1)
	go func() {
		sub, derr := svc.DownloadForMovie(ctx, movie.ID, Candidate{
			ID:       "401",
			Provider: string(ProviderKindOpenSubtitles),
			Language: "en",
			FileID:   401,
		})
		resCh <- dlRes{sub: sub, err: derr}
	}()

	select {
	case <-dlEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for provider download to enter")
	}

	switch change {
	case "settings":
		cfg.SingleLanguageNoSuffix = false
		if _, err := svc.SaveSettings(ctx, cfg); err != nil {
			t.Fatal(err)
		}
	case "profile":
		if _, err := svc.UpdateProfile(ctx, prof.ID, Profile{
			ID: prof.ID, Name: "FrOnly", Items: []LanguageItem{{Code2: "fr"}},
		}); err != nil {
			t.Fatalf("UpdateProfile: %v", err)
		}
	}
	unlock()

	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("DownloadForMovie failed: %v", res.err)
		}
		suffixedSub := filepath.Join(movieDir, "ProfileFilm.en.srt")
		wantEnPath := suffixedSub
		if change == "" {
			wantEnPath = unsuffixedSub
		}
		if res.sub.Path != wantEnPath {
			t.Fatalf("English subtitle path = %q, want %q", res.sub.Path, wantEnPath)
		}
		if got, err := os.ReadFile(wantEnPath); err != nil || strings.TrimSpace(string(got)) != strings.TrimSpace(enSRT) {
			t.Fatalf("English sidecar contents = %q err=%v", string(got), err)
		}
		if change == "" {
			if _, err := os.Stat(suffixedSub); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected suffixed English sidecar: %v", err)
			}
		} else if got, err := os.ReadFile(unsuffixedSub); err != nil || string(got) != frUnsuffixedSRT {
			t.Fatalf("pre-existing unsuffixed French subtitle was overwritten: got %q err=%v", string(got), err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for download completion")
	}
}

// libraryDir is a temp folder named without symlinks, as the journal
// follows none below a root folder.
func libraryDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// addRootFolders creates each folder and records it as a root folder.
func addRootFolders(t *testing.T, st *store.Store, paths ...string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	for _, p := range paths {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := st.WriteQueries().CreateRootFolder(context.Background(), sqlc.CreateRootFolderParams{Path: p, Accessible: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEpisodeSubtitlesAreWrittenAndDeletedUnderTheSeriesLock(t *testing.T) {
	ctx := context.Background()
	dir := libraryDir(t)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := filepath.Join(dir, "tv")
	addRootFolders(t, st, root)

	const srt = "1\n00:00:01,000 --> 00:00:02,000\nEpisode subtitle\n"
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok"})
		case "/download":
			_ = json.NewEncoder(w).Encode(map[string]any{"link": srvURL + "/ep.srt"})
		case "/ep.srt":
			_, _ = io.WriteString(w, srt)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	srvURL = srv.URL
	svc := NewService(st, srv.Client(), nil, nil)
	if err := svc.SeedDefaults(ctx); err != nil {
		t.Fatal(err)
	}
	osCfg, _ := json.Marshal(OpenSubtitlesSettings{BaseURL: srv.URL, APIKey: "key", Username: "u", Password: "p"})
	if _, err := svc.UpdateProvider(ctx, ProviderKindOpenSubtitles, true, 1, osCfg); err != nil {
		t.Fatal(err)
	}

	q := st.WriteQueries()
	now := time.Now().UTC().Format(time.RFC3339)
	qp, err := q.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	seriesDir := filepath.Join(root, "Severance")
	series, err := q.CreateSeries(ctx, sqlc.CreateSeriesParams{
		TvdbID: 371980, Title: "Severance", CleanTitle: "severance", SortTitle: "severance", TitleSlug: "severance",
		Status: "continuing", SeriesType: "standard", Path: seriesDir, RootFolderPath: root,
		QualityProfileID: qp.ID, Monitored: 1, GenresJson: "[]", ImagesJson: "[]", RatingsJson: "{}", AddedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(seriesDir, "Season 1", "Severance.S01E01.mkv")
	if err := os.MkdirAll(filepath.Dir(video), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(video, []byte("episode"), 0o644); err != nil {
		t.Fatal(err)
	}
	ef, err := q.CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
		SeriesID: series.ID, SeasonNumber: 1, RelativePath: "Season 1/Severance.S01E01.mkv", Path: video,
		Size: 7, DateAdded: now, QualityJson: "{}", LanguagesJson: "[]",
	})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := q.CreateEpisode(ctx, sqlc.CreateEpisodeParams{
		SeriesID: series.ID, TvdbID: 1, SeasonNumber: 1, EpisodeNumber: 1, Title: "Good News About Hell",
		AirDate: "2022-02-18", Monitored: 1, EpisodeFileID: sql.NullInt64{Int64: ef.ID, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	cand := Candidate{ID: "1", FileID: 1, Provider: string(ProviderKindOpenSubtitles), Language: "en"}

	held, err := fsjournal.LockMedia(ctx, st, fsjournal.Series(series.ID))
	if err != nil {
		t.Fatal(err)
	}
	expiring, cancelExpiring := context.WithTimeout(ctx, 50*time.Millisecond)
	_, err = svc.DownloadForEpisode(expiring, ep.ID, cand)
	cancelExpiring()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("download while the series is locked = %v, want it to wait for the lock", err)
	}

	type result struct {
		sub DiskSubtitle
		err error
	}
	downloaded := make(chan result, 1)
	go func() {
		sub, err := svc.DownloadForEpisode(ctx, ep.ID, cand)
		downloaded <- result{sub, err}
	}()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := fsjournal.WaitForContention(waitCtx, st, fsjournal.Series(series.ID)); err != nil {
		t.Fatalf("the download did not wait for the series lock: %v", err)
	}
	held.Unlock()
	var res result
	select {
	case res = <-downloaded:
	case <-waitCtx.Done():
		t.Fatal("the download did not finish once the lock was free")
	}
	sub, err := res.sub, res.err
	if err != nil {
		t.Fatalf("DownloadForEpisode: %v", err)
	}
	if got, err := os.ReadFile(sub.Path); err != nil || string(got) != srt || filepath.Dir(sub.Path) != filepath.Dir(video) {
		t.Fatalf("subtitle at %q = %q, %v; want it beside the episode", sub.Path, got, err)
	}

	if held, err = fsjournal.LockMedia(ctx, st, fsjournal.Series(series.ID)); err != nil {
		t.Fatal(err)
	}
	blocked, cancelBlocked := context.WithTimeout(ctx, 50*time.Millisecond)
	err = svc.DeleteEpisodeSubtitle(blocked, ep.ID, sub.Path)
	cancelBlocked()
	held.Unlock()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("delete while the series is locked = %v, want it to wait for the lock", err)
	}
	if _, err := os.Lstat(sub.Path); err != nil {
		t.Fatalf("subtitle after a delete that waited: %v", err)
	}

	if err := svc.DeleteEpisodeSubtitle(ctx, ep.ID, sub.Path); err != nil {
		t.Fatalf("DeleteEpisodeSubtitle: %v", err)
	}
	if _, err := os.Lstat(sub.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("subtitle after delete: %v", err)
	}
	hist, total, err := svc.ListHistory(ctx, 1, 25)
	if err != nil || total != 2 {
		t.Fatalf("history = %+v (%d), %v; want the download and the delete", hist, total, err)
	}
	actions := map[string]int{}
	for _, h := range hist {
		if h.SeriesID != nil && *h.SeriesID == series.ID && h.EpisodeID != nil && *h.EpisodeID == ep.ID && h.SubtitlePath == sub.Path {
			actions[h.Action]++
		}
	}
	if actions["downloaded"] != 1 || actions["deleted"] != 1 {
		t.Fatalf("history actions for the episode's subtitle = %v; want one downloaded and one deleted", actions)
	}
}

func TestASubtitleReplacementTheCatalogRefusesKeepsTheOldSubtitle(t *testing.T) {
	dir := libraryDir(t)
	write := newSidecarWriter(t, dir)
	dest := filepath.Join(dir, "Film.en.srt")
	if err := write(dest, []byte("old")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	addRootFolders(t, st, dir)
	svc := NewService(st, nil, nil, nil)
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(1))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	refused := errors.New("history refused")
	if err := svc.writeSidecar(ctx, lock, dest, []byte("new"), func(*sqlc.Queries) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("write with a refused commit = %v", err)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "old" {
		t.Fatalf("subtitle = %q, %v; want the old one kept", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), fsjournal.TempFileSuffix) {
			t.Fatalf("the refused write left its temp file %q", e.Name())
		}
	}
}

func TestASubtitleDeleteInAFolderTheServiceCannotWriteKeepsTheSubtitleAndRecordsNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes any folder")
	}
	ctx := context.Background()
	dir := libraryDir(t)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := filepath.Join(dir, "movies")
	addRootFolders(t, st, root)
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{Name: "HD", ItemsJson: "[]", LanguageID: 1})
	if err != nil {
		t.Fatal(err)
	}
	movieDir := filepath.Join(root, "Arrival (2016)")
	video := filepath.Join(movieDir, "Arrival (2016).mkv")
	sub := filepath.Join(movieDir, "Arrival (2016).en.srt")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{video, sub} {
		if err := os.WriteFile(p, []byte(filepath.Base(p)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	movie, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID: 329865, Title: "Arrival", Year: 2016, Status: "released", MinimumAvailability: "released",
		Path: movieDir, RootFolderPath: root, QualityProfileID: qp.ID, OriginalLanguageID: 1,
		GenresJson: "[]", RatingsJson: "{}", ImagesJson: "[]", AddedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID: movie.ID, RelativePath: filepath.Base(video), Path: video, Size: int64(len(filepath.Base(video))),
		DateAdded: time.Now().UTC().Format(time.RFC3339), QualityJson: "{}", LanguagesJson: "[]",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(movieDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(movieDir, 0o755) })

	svc := NewService(st, http.DefaultClient, nil, nil)
	if err := svc.DeleteMovieSubtitle(ctx, movie.ID, sub); err == nil || !strings.Contains(err.Error(), "write and search access") {
		t.Fatalf("delete from an unwritable subtitle directory = %v; want a write-access refusal", err)
	}
	if b, err := os.ReadFile(sub); err != nil || string(b) != filepath.Base(sub) {
		t.Fatalf("subtitle = %q, %v; want it kept", b, err)
	}
	if hist, total, err := svc.ListHistory(ctx, 1, 25); err != nil || total != 0 {
		t.Fatalf("history = %+v (%d), %v; want no delete recorded", hist, total, err)
	}
}
