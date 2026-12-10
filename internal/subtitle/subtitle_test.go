package subtitle

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/nklmilojevic/telecine/internal/domain"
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

	// BuildSidecarPath & DeleteSidecarSafely safety checks.
	sidecar := BuildSidecarPath(video, "fr", true, false, false)
	if filepath.Base(sidecar) != "Dune (2021).fr.forced.srt" {
		t.Fatalf("unexpected sidecar path: %s", sidecar)
	}
	if err := DeleteSidecarSafely(video, filepath.Join(filepath.Dir(dir), "escape.srt")); !errors.Is(err, ErrInvalidSubtitlePath) {
		t.Fatalf("expected ErrInvalidSubtitlePath for path outside video dir, got %v", err)
	}
	if err := DeleteSidecarSafely(video, video); !errors.Is(err, ErrInvalidSubtitlePath) {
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
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "telecine.db")
	ctx := context.Background()

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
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

	// Delete sidecar and verify removal.
	if err := svc.DeleteMovieSubtitle(ctx, movie.ID, res.Downloaded[0].Path); err != nil {
		t.Fatalf("DeleteMovieSubtitle: %v", err)
	}
	if _, err := os.Stat(res.Downloaded[0].Path); !os.IsNotExist(err) {
		t.Fatalf("expected sidecar to be removed")
	}
}
