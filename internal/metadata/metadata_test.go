package metadata_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/store"
)

const matrixTMDBFixture = `{
  "id": 603,
  "imdb_id": "tt0133093",
  "title": "The Matrix",
  "original_title": "The Matrix",
  "original_language": "en",
  "overview": "Set in the 22nd century, The Matrix tells the story of a computer hacker.",
  "release_date": "1999-03-31",
  "runtime": 136,
  "status": "Released",
  "homepage": "https://www.warnerbros.com/movies/matrix",
  "poster_path": "/f89U3ADr1oiB1s9GkdPOEpXUk5H.jpg",
  "backdrop_path": "/icmmSD4vTTDKOq2vvdulafOGw93.jpg",
  "popularity": 95.4,
  "vote_average": 8.2,
  "vote_count": 25432,
  "genres": [
    {"id": 28, "name": "Action"},
    {"id": 878, "name": "Science Fiction"}
  ],
  "production_companies": [
    {"id": 79, "name": "Village Roadshow Pictures"},
    {"id": 174, "name": "Warner Bros. Pictures"}
  ],
  "belongs_to_collection": {
    "id": 2344,
    "name": "The Matrix Collection",
    "poster_path": "/bV9qTVHTVf0gkW0j7p7M0ILD4pG.jpg",
    "backdrop_path": "/bRm2DEgUiYciDw3myHuYFInD7la.jpg"
  },
  "external_ids": {
    "imdb_id": "tt0133093"
  },
  "alternative_titles": {
    "titles": [
      {"iso_3166_1": "US", "title": "The Matrix", "type": ""},
      {"iso_3166_1": "US", "title": "Matrix", "type": "short"},
      {"iso_3166_1": "FR", "title": "La Matrice", "type": ""}
    ]
  },
  "translations": {
    "translations": [
      {
        "iso_3166_1": "DE",
        "iso_639_1": "de",
        "data": {"title": "Matrix", "overview": "German overview"}
      },
      {
        "iso_3166_1": "JP",
        "iso_639_1": "ja",
        "data": {"title": "マトリックス", "overview": "JP overview"}
      }
    ]
  },
  "release_dates": {
    "results": [
      {
        "iso_3166_1": "DE",
        "release_dates": [
          {"certification": "16", "release_date": "1999-06-17T00:00:00.000Z", "type": 3}
        ]
      },
      {
        "iso_3166_1": "US",
        "release_dates": [
          {"certification": "R", "release_date": "1999-03-31T00:00:00.000Z", "type": 3},
          {"certification": "R", "release_date": "1999-09-21T00:00:00.000Z", "type": 5},
          {"certification": "", "release_date": "2001-05-01T00:00:00.000Z", "type": 4}
        ]
      }
    ]
  },
  "images": {
    "posters": [{"file_path": "/f89U3ADr1oiB1s9GkdPOEpXUk5H.jpg"}],
    "backdrops": [{"file_path": "/icmmSD4vTTDKOq2vvdulafOGw93.jpg"}]
  }
}`

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return st
}

func TestTMDBLookupSearchIMDBAndCollection(t *testing.T) {
	var movieCalls atomic.Int32
	var seenAppend atomic.Value
	var seenSearchQuery atomic.Value
	var seenSearchYear atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "Bearer tmdb-read-token-xyz" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/603":
			movieCalls.Add(1)
			seenAppend.Store(r.URL.Query().Get("append_to_response"))
			w.Header().Set("ETag", `"matrix-v1"`)
			_, _ = w.Write([]byte(matrixTMDBFixture))
		case "/find/tt0133093":
			if r.URL.Query().Get("external_source") != "imdb_id" {
				http.Error(w, "bad external_source", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"movie_results":[{"id":603,"title":"The Matrix","release_date":"1999-03-31"}]}`))
		case "/search/movie":
			seenSearchQuery.Store(r.URL.Query().Get("query"))
			seenSearchYear.Store(r.URL.Query().Get("year"))
			_, _ = w.Write([]byte(`{"results":[{"id":603,"title":"The Matrix","original_title":"The Matrix","original_language":"en","release_date":"1999-03-31","poster_path":"/f89.jpg","vote_average":8.2,"vote_count":25432}]}`))
		case "/collection/2344":
			_, _ = w.Write([]byte(`{"id":2344,"name":"The Matrix Collection","overview":"Sci-fi trilogy","poster_path":"/col.jpg","backdrop_path":"/colbg.jpg","parts":[{"id":603,"title":"The Matrix","release_date":"1999-03-31"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fixedNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	client := metadata.NewTMDBClient(metadata.TMDBConfig{
		BaseURL:         srv.URL,
		ReadAccessToken: "tmdb-read-token-xyz",
		Country:         "US",
		RateLimiter:     metadata.NewRateLimiter(100, 10),
		Now:             func() time.Time { return fixedNow },
	})

	ctx := context.Background()
	movie, err := client.LookupTMDB(ctx, 603)
	if err != nil {
		t.Fatalf("LookupTMDB: %v", err)
	}
	if movieCalls.Load() != 1 {
		t.Fatalf("expected single HTTP call for LookupTMDB, got %d", movieCalls.Load())
	}
	if got, _ := seenAppend.Load().(string); got != "alternative_titles,external_ids,release_dates,images,translations" {
		t.Fatalf("unexpected append_to_response: %q", got)
	}

	if movie.TMDBID != 603 || movie.IMDbID != "tt0133093" {
		t.Fatalf("unexpected IDs: tmdb=%d imdb=%q", movie.TMDBID, movie.IMDbID)
	}
	if movie.Title != "The Matrix" || movie.SortTitle != "matrix, the" || movie.CleanTitle != "thematrix" {
		t.Fatalf("unexpected titles: title=%q sort=%q clean=%q", movie.Title, movie.SortTitle, movie.CleanTitle)
	}
	if movie.Year != 1999 || movie.Runtime != 136 || movie.OriginalLanguage != domain.LanguageEnglish {
		t.Fatalf("unexpected core fields: year=%d runtime=%d lang=%+v", movie.Year, movie.Runtime, movie.OriginalLanguage)
	}
	if movie.Certification != "R" || movie.Studio != "Village Roadshow Pictures" || movie.Website != "https://www.warnerbros.com/movies/matrix" {
		t.Fatalf("unexpected metadata fields: cert=%q studio=%q website=%q", movie.Certification, movie.Studio, movie.Website)
	}
	if len(movie.Genres) != 2 || movie.Genres[0] != "Action" || movie.Genres[1] != "Science Fiction" {
		t.Fatalf("unexpected genres: %+v", movie.Genres)
	}
	if movie.Collection == nil || movie.Collection.TMDBID != 2344 || movie.Collection.Title != "The Matrix Collection" {
		t.Fatalf("unexpected collection: %+v", movie.Collection)
	}
	if movie.Ratings.TMDB == nil || movie.Ratings.TMDB.Value != 8.2 || movie.Ratings.TMDB.Votes != 25432 {
		t.Fatalf("unexpected TMDB rating: %+v", movie.Ratings.TMDB)
	}
	if len(movie.Images) != 2 || movie.Images[0].CoverType != domain.ImageTypePoster || movie.Images[1].CoverType != domain.ImageTypeFanart {
		t.Fatalf("unexpected images: %+v", movie.Images)
	}
	if movie.InCinemas == nil || movie.InCinemas.Format("2006-01-02") != "1999-03-31" {
		t.Fatalf("unexpected InCinemas: %v", movie.InCinemas)
	}
	if movie.PhysicalRelease == nil || movie.PhysicalRelease.Format("2006-01-02") != "1999-09-21" {
		t.Fatalf("unexpected PhysicalRelease: %v", movie.PhysicalRelease)
	}
	if movie.DigitalRelease == nil || movie.DigitalRelease.Format("2006-01-02") != "2001-05-01" {
		t.Fatalf("unexpected DigitalRelease: %v", movie.DigitalRelease)
	}
	if movie.Status != domain.MovieStatusReleased {
		t.Fatalf("expected released status, got %s", movie.Status)
	}

	// Alt titles deduplicated across alternative_titles and translations (primary "The Matrix" excluded, "Matrix" appears once).
	if len(movie.AlternateTitles) != 3 {
		t.Fatalf("expected 3 deduplicated alt titles, got %d: %+v", len(movie.AlternateTitles), movie.AlternateTitles)
	}
	if movie.AlternateTitles[0].Title != "Matrix" || movie.AlternateTitles[0].CleanTitle != "matrix" {
		t.Fatalf("unexpected first alt title: %+v", movie.AlternateTitles[0])
	}
	if movie.AlternateTitles[1].Title != "La Matrice" || movie.AlternateTitles[1].CleanTitle != "lamatrice" {
		t.Fatalf("unexpected second alt title: %+v", movie.AlternateTitles[1])
	}

	// LookupIMDB resolves via /find then /movie/603
	byIMDB, err := client.LookupIMDB(ctx, "133093")
	if err != nil {
		t.Fatalf("LookupIMDB: %v", err)
	}
	if byIMDB.TMDBID != 603 {
		t.Fatalf("expected TMDBID 603 from LookupIMDB, got %d", byIMDB.TMDBID)
	}

	// Search extracts trailing 4-digit year
	results, err := client.Search(ctx, "The Matrix (1999)")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 1 || results[0].TMDBID != 603 {
		t.Fatalf("unexpected search results: %+v", results)
	}
	if got, _ := seenSearchQuery.Load().(string); got != "The Matrix" {
		t.Fatalf("expected extracted query 'The Matrix', got %q", got)
	}
	if got, _ := seenSearchYear.Load().(string); got != "1999" {
		t.Fatalf("expected extracted year '1999', got %q", got)
	}

	// Standalone year title like "1917" must not strip its title
	if _, err := client.Search(ctx, "1917"); err != nil {
		t.Fatalf("Search 1917: %v", err)
	}
	if got, _ := seenSearchQuery.Load().(string); got != "1917" {
		t.Fatalf("expected query '1917' intact, got %q", got)
	}
	if got, _ := seenSearchYear.Load().(string); got != "" {
		t.Fatalf("expected empty year for '1917', got %q", got)
	}

	// Collection
	col, err := client.Collection(ctx, 2344)
	if err != nil {
		t.Fatalf("Collection: %v", err)
	}
	if col.TMDBID != 2344 || col.Title != "The Matrix Collection" || len(col.Movies) != 1 {
		t.Fatalf("unexpected collection: %+v", col)
	}
}

func TestTMDBCertificationCountryFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": 100,
			"title": "Fallback Film",
			"release_date": "2024-01-10",
			"release_dates": {
				"results": [
					{"iso_3166_1": "US", "release_dates": [{"certification": "PG-13", "release_date": "2024-01-10T00:00:00Z", "type": 3}]}
				]
			}
		}`))
	}))
	defer srv.Close()

	client := metadata.NewTMDBClient(metadata.TMDBConfig{
		BaseURL:     srv.URL,
		APIKey:      "k",
		Country:     "FR",
		RateLimiter: metadata.NewRateLimiter(100, 10),
	})
	movie, err := client.LookupTMDB(context.Background(), 100)
	if err != nil {
		t.Fatalf("LookupTMDB: %v", err)
	}
	if movie.Certification != "PG-13" {
		t.Fatalf("expected US fallback certification PG-13, got %q", movie.Certification)
	}
}

func TestCachedProviderHitAdaptiveTTLsETag304AndForceRefresh(t *testing.T) {
	st := openTestStore(t)

	var hits atomic.Int32
	var titleVersion atomic.Int32
	titleVersion.Store(1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/movie/603":
			if r.Header.Get("If-None-Match") == `"etag-603"` {
				w.Header().Set("ETag", `"etag-603"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"etag-603"`)
			w.Header().Set("Content-Type", "application/json")
			if titleVersion.Load() == 1 {
				_, _ = w.Write([]byte(matrixTMDBFixture))
			} else {
				_, _ = w.Write([]byte(strings.Replace(matrixTMDBFixture, `"The Matrix"`, `"The Matrix Reloaded Title"`, 1)))
			}
		case "/movie/9001":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": 9001,
				"title": "Upcoming Release",
				"release_date": "2026-12-25",
				"release_dates": {
					"results": [{"iso_3166_1": "US", "release_dates": [{"release_date": "2026-12-25T00:00:00Z", "type": 3}]}]
				}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	client := metadata.NewTMDBClient(metadata.TMDBConfig{
		BaseURL:     srv.URL,
		APIKey:      "test-key",
		RateLimiter: metadata.NewRateLimiter(100, 10),
		Now:         clock,
	})
	cached := metadata.NewCachedProvider(client, st, metadata.CacheConfig{
		ActiveTTL:  24 * time.Hour,
		ArchiveTTL: 14 * 24 * time.Hour,
		SearchTTL:  1 * time.Hour,
		Now:        clock,
	})

	ctx := context.Background()

	// 1. Archive title (1999) gets 14d TTL and caches on first miss
	m1, err := cached.LookupTMDB(ctx, 603)
	if err != nil {
		t.Fatalf("first LookupTMDB: %v", err)
	}
	if m1.Title != "The Matrix" || hits.Load() != 1 {
		t.Fatalf("unexpected first lookup: title=%q hits=%d", m1.Title, hits.Load())
	}

	entry, err := st.ReadQueries().GetMetadataCache(ctx, "tmdb:movie:603")
	if err != nil {
		t.Fatalf("GetMetadataCache: %v", err)
	}
	if entry.ExpiresAt != now.Add(14*24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("expected 14d archive TTL, got expires_at=%s (now=%s)", entry.ExpiresAt, now.Format(time.RFC3339))
	}

	// 2. Active/unreleased title gets 24h TTL
	mActive, err := cached.LookupTMDB(ctx, 9001)
	if err != nil {
		t.Fatalf("LookupTMDB active: %v", err)
	}
	if mActive.Status != domain.MovieStatusAnnounced {
		t.Fatalf("expected announced status for upcoming movie, got %s", mActive.Status)
	}
	activeEntry, err := st.ReadQueries().GetMetadataCache(ctx, "tmdb:movie:9001")
	if err != nil {
		t.Fatalf("GetMetadataCache active: %v", err)
	}
	if activeEntry.ExpiresAt != now.Add(24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("expected 24h active TTL, got expires_at=%s", activeEntry.ExpiresAt)
	}

	// 3. Cache hit makes 0 extra HTTP calls
	beforeHits := hits.Load()
	m2, err := cached.LookupTMDB(ctx, 603)
	if err != nil {
		t.Fatalf("cached LookupTMDB: %v", err)
	}
	if hits.Load() != beforeHits || m2.Title != "The Matrix" {
		t.Fatalf("expected cache hit with 0 HTTP calls, hits=%d->%d", beforeHits, hits.Load())
	}

	// 4. Expire cache -> triggers ETag If-None-Match -> 304 Not Modified refreshes expires_at
	now = now.Add(15 * 24 * time.Hour)
	m3, err := cached.LookupTMDB(ctx, 603)
	if err != nil {
		t.Fatalf("ETag revalidation LookupTMDB: %v", err)
	}
	if hits.Load() != beforeHits+1 || m3.Title != "The Matrix" {
		t.Fatalf("expected 1 revalidation call returning cached payload, hits=%d title=%q", hits.Load(), m3.Title)
	}
	revalidated, err := st.ReadQueries().GetMetadataCache(ctx, "tmdb:movie:603")
	if err != nil {
		t.Fatalf("GetMetadataCache after 304: %v", err)
	}
	if revalidated.ExpiresAt != now.Add(14*24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("expected refreshed expires_at=%s, got %s", now.Add(14*24*time.Hour).Format(time.RFC3339), revalidated.ExpiresAt)
	}

	// 5. WithForceRefresh bypasses fresh cache and fetches updated payload
	titleVersion.Store(2)
	m4, err := cached.LookupTMDB(metadata.WithForceRefresh(ctx), 603)
	if err != nil {
		t.Fatalf("ForceRefresh LookupTMDB: %v", err)
	}
	if m4.Title != "The Matrix Reloaded Title" || hits.Load() != beforeHits+2 {
		t.Fatalf("expected fresh fetch on WithForceRefresh, title=%q hits=%d", m4.Title, hits.Load())
	}
}

func TestRateLimiterAndRetryAfterAndSecretRedaction(t *testing.T) {
	// 1. Burst + sustained pacing
	limiter := metadata.NewRateLimiter(25, 2) // 2 burst, then 40ms per token
	ctx := context.Background()

	start := time.Now()
	for i := range 4 {
		if err := limiter.Wait(ctx); err != nil {
			t.Fatalf("Wait %d: %v", i, err)
		}
	}
	elapsed := time.Since(start)
	// First 2 are immediate (burst=2); 3rd and 4th require ~80ms total.
	if elapsed < 55*time.Millisecond {
		t.Fatalf("expected rate limiter pacing >= 55ms for 4 requests at 25/s burst 2, got %v", elapsed)
	}

	// Context cancellation aborts Wait promptly
	cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	slowLimiter := metadata.NewRateLimiter(1, 1)
	if err := slowLimiter.Wait(context.Background()); err != nil {
		t.Fatalf("consume burst token: %v", err)
	}
	if err := slowLimiter.Wait(cancelCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded from Wait, got %v", err)
	}

	// 2. HTTP 429 Retry-After + secret redaction on errors
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if r.URL.Path == "/movie/603" && n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.URL.Path == "/movie/603" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(matrixTMDBFixture))
			return
		}
		// Echo secret in 500 body to prove Redactor scrubs error messages
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("upstream failed for key super-secret-v3-key and Bearer super-secret-bearer"))
	}))
	defer srv.Close()

	queryClient := metadata.NewTMDBClient(metadata.TMDBConfig{
		BaseURL:     srv.URL,
		APIKey:      "super-secret-v3-key",
		RateLimiter: metadata.NewRateLimiter(100, 10),
		Redactor:    config.NewRedactor("super-secret-bearer"),
	})

	// Retry succeeds after 429
	m, err := queryClient.LookupTMDB(context.Background(), 603)
	if err != nil {
		t.Fatalf("expected 429 retry to succeed, got %v", err)
	}
	if m.TMDBID != 603 || attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts for 429 retry, got %d", attempts.Load())
	}

	// Secret redaction on HTTP error
	_, err = queryClient.LookupTMDB(context.Background(), 777)
	if err == nil {
		t.Fatal("expected error for HTTP 500")
	}
	if strings.Contains(err.Error(), "super-secret-v3-key") || strings.Contains(err.Error(), "super-secret-bearer") {
		t.Fatalf("secret leaked in error message: %v", err)
	}

	// Secret redaction on transport error (URL contains ?api_key=...)
	badClient := metadata.NewTMDBClient(metadata.TMDBConfig{
		BaseURL:     "http://127.0.0.1:1",
		APIKey:      "super-secret-v3-key",
		RateLimiter: metadata.NewRateLimiter(100, 10),
	})
	_, err = badClient.LookupTMDB(context.Background(), 603)
	if err == nil {
		t.Fatal("expected transport error")
	}
	if strings.Contains(err.Error(), "super-secret-v3-key") {
		t.Fatalf("api key leaked in transport error: %v", err)
	}
}

func TestRadarrProxyGuardAndRadarrVideoPayload(t *testing.T) {
	if _, err := metadata.NewRadarrProxyProvider(metadata.RadarrProxyConfig{}); !errors.Is(err, metadata.ErrProxyDisabled) {
		t.Fatalf("expected ErrProxyDisabled by default, got %v", err)
	}
	if _, err := metadata.NewRadarrProxyProvider(metadata.RadarrProxyConfig{Enabled: true}); !errors.Is(err, metadata.ErrProxyDisabled) {
		t.Fatalf("expected ErrProxyDisabled when BaseURL missing, got %v", err)
	}
	if _, err := metadata.NewRadarrProxyProvider(metadata.RadarrProxyConfig{
		Enabled: true,
		BaseURL: metadata.DefaultRadarrProxyBaseURL,
	}); err != nil {
		t.Fatalf("expected DefaultRadarrProxyBaseURL to be accepted, got %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search":
			if r.URL.Query().Get("q") != "2 fast" {
				http.Error(w, "bad query", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`[{
				"TmdbId": 584,
				"ImdbId": "tt0322259",
				"Title": "2 Fast 2 Furious",
				"OriginalTitle": "2 Fast 2 Furious",
				"Year": 2003,
				"Runtime": 108,
				"InCinema": "2003-06-05T00:00:00Z",
				"DigitalRelease": "2003-10-23T00:00:00Z",
				"PhysicalRelease": "2003-08-29T00:00:00Z",
				"OriginalLanguage": "en",
				"Certifications": [
					{"Country": "DE", "Certification": "16"},
					{"Country": "US", "Certification": "PG-13"}
				],
				"MovieRatings": {
					"Tmdb": {"Count": 8589, "Value": 6.525, "Type": "User"},
					"Imdb": {"Count": 333209, "Value": 6.0, "Type": "User"},
					"RottenTomatoes": {"Count": 0, "Value": 36, "Type": "Critic"}
				},
				"Ratings": [
					{"Count": 8589, "Value": 6.525, "Origin": "Tmdb", "Type": "User"}
				],
				"Images": [
					{"CoverType": "Poster", "Url": "https://image.tmdb.org/t/p/original/6nDZExrDKIXvSAghsFKVFRVJuSf.jpg"},
					{"CoverType": "Fanart", "Url": "https://image.tmdb.org/t/p/original/90ooE5SbUEO0OVJHewNO7pgySb6.jpg"}
				],
				"Collection": {"TmdbId": 9485, "Name": "The Fast and the Furious Collection"},
				"Studio": "Ardustry Entertainment",
				"YoutubeTrailerId": "fDooSsgINLQ",
				"Genres": ["Action", "Crime", "Thriller"],
				"Translations": [
					{"Title": "2 Fast 2 Furious", "Overview": "Brian O'Conner returns to Miami.", "Language": "en-US"}
				]
			}]`))
		case "/movie/603":
			_, _ = w.Write([]byte(`{
				"tmdbId": 603,
				"imdbId": "tt0133093",
				"title": "The Matrix",
				"year": 1999,
				"runtime": 136,
				"inCinemas": "1999-03-31T00:00:00Z",
				"digitalRelease": "2001-05-01T00:00:00Z",
				"originalLanguage": {"id": 1, "name": "English"},
				"alternativeTitles": [{"title": "Matrix"}]
			}`))
		case "/movie/imdb/tt0322259":
			_, _ = w.Write([]byte(`[{"TmdbId": 584, "ImdbId": "tt0322259", "Title": "2 Fast 2 Furious", "Year": 2003, "OriginalLanguage": "en"}]`))
		case "/movie/collection/9485":
			_, _ = w.Write([]byte(`{
				"TmdbId": 9485,
				"Name": "The Fast and the Furious Collection",
				"Overview": "Street racing series.",
				"Images": [{"CoverType": "Poster", "Url": "https://image.tmdb.org/t/p/original/col.jpg"}],
				"Parts": [{"TmdbId": 584, "Title": "2 Fast 2 Furious", "Year": 2003}]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	proxy, err := metadata.NewRadarrProxyProvider(metadata.RadarrProxyConfig{
		Enabled:     true,
		BaseURL:     srv.URL,
		RateLimiter: metadata.NewRateLimiter(100, 10),
	})
	if err != nil {
		t.Fatalf("NewRadarrProxyProvider: %v", err)
	}

	ctx := context.Background()

	results, err := proxy.Search(ctx, "2 fast")
	if err != nil {
		t.Fatalf("proxy.Search: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 search result, got %d", len(results))
	}
	fast := results[0]
	if fast.TMDBID != 584 || fast.IMDbID != "tt0322259" || fast.OriginalLanguage != domain.LanguageEnglish {
		t.Fatalf("unexpected search movie core fields: %+v", fast)
	}
	if fast.Certification != "PG-13" || fast.InCinemas == nil || fast.Overview != "Brian O'Conner returns to Miami." {
		t.Fatalf("unexpected search movie details: cert=%q inCinemas=%v overview=%q", fast.Certification, fast.InCinemas, fast.Overview)
	}
	if fast.Ratings.TMDB == nil || fast.Ratings.TMDB.Votes != 8589 || fast.Ratings.IMDb == nil || fast.Ratings.IMDb.Votes != 333209 || fast.Ratings.RottenTomatoes == nil || fast.Ratings.RottenTomatoes.Type != domain.RatingTypeCritic {
		t.Fatalf("unexpected search ratings: %+v", fast.Ratings)
	}
	if len(fast.Images) != 2 || fast.Images[0].CoverType != domain.ImageTypePoster || fast.Images[0].RemoteURL == "" || fast.Images[0].URL != fast.Images[0].RemoteURL {
		t.Fatalf("unexpected search images: %+v", fast.Images)
	}
	if fast.Collection == nil || fast.Collection.TMDBID != 9485 || fast.Collection.Title != "The Fast and the Furious Collection" {
		t.Fatalf("unexpected search collection: %+v", fast.Collection)
	}

	byIMDB, err := proxy.LookupIMDB(ctx, "tt0322259")
	if err != nil {
		t.Fatalf("proxy.LookupIMDB: %v", err)
	}
	if byIMDB.TMDBID != 584 {
		t.Fatalf("expected TMDBID 584 from array LookupIMDB, got %d", byIMDB.TMDBID)
	}

	col, err := proxy.Collection(ctx, 9485)
	if err != nil {
		t.Fatalf("proxy.Collection: %v", err)
	}
	if col.TMDBID != 9485 || col.Title != "The Fast and the Furious Collection" || len(col.Movies) != 1 || len(col.Images) != 1 || col.Images[0].CoverType != domain.ImageTypePoster {
		t.Fatalf("unexpected collection: %+v", col)
	}

	m, err := proxy.LookupTMDB(ctx, 603)
	if err != nil {
		t.Fatalf("proxy.LookupTMDB: %v", err)
	}
	if m.TMDBID != 603 || m.IMDbID != "tt0133093" || m.OriginalLanguage != domain.LanguageEnglish || len(m.AlternateTitles) != 1 {
		t.Fatalf("unexpected proxy movie: %+v", m)
	}
}

func TestOMDbRatingEnrichment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("i") == "tt9999999" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"Response": "True",
			"imdbRating": "8.7",
			"imdbVotes": "2,084,123",
			"Metascore": "73",
			"Ratings": [
				{"Source": "Internet Movie Database", "Value": "8.7/10"},
				{"Source": "Rotten Tomatoes", "Value": "83%"},
				{"Source": "Metacritic", "Value": "73/100"}
			]
		}`))
	}))
	defer srv.Close()

	// Disabled when APIKey is empty
	disabled := metadata.NewOMDbEnricher(metadata.OMDbConfig{BaseURL: srv.URL})
	m := &domain.Movie{IMDbID: "tt0133093"}
	if err := disabled.Enrich(context.Background(), m); err != nil {
		t.Fatalf("disabled Enrich: %v", err)
	}
	if m.Ratings.IMDb != nil || m.Ratings.RottenTomatoes != nil {
		t.Fatalf("expected no ratings when disabled, got %+v", m.Ratings)
	}

	// Enabled merges ratings
	enabled := metadata.NewOMDbEnricher(metadata.OMDbConfig{
		APIKey:  "omdb-key",
		BaseURL: srv.URL,
	})
	if err := enabled.Enrich(context.Background(), m); err != nil {
		t.Fatalf("enabled Enrich: %v", err)
	}
	if m.Ratings.IMDb == nil || m.Ratings.IMDb.Value != 8.7 || m.Ratings.IMDb.Votes != 2084123 {
		t.Fatalf("unexpected IMDb rating: %+v", m.Ratings.IMDb)
	}
	if m.Ratings.RottenTomatoes == nil || m.Ratings.RottenTomatoes.Value != 83 {
		t.Fatalf("unexpected RottenTomatoes rating: %+v", m.Ratings.RottenTomatoes)
	}
	if m.Ratings.Metacritic == nil || m.Ratings.Metacritic.Value != 73 {
		t.Fatalf("unexpected Metacritic rating: %+v", m.Ratings.Metacritic)
	}

	// Degrades gracefully on upstream failure
	failing := &domain.Movie{IMDbID: "tt9999999"}
	if err := enabled.Enrich(context.Background(), failing); err != nil {
		t.Fatalf("expected non-fatal nil error on OMDb failure, got %v", err)
	}
}
