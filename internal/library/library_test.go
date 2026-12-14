package library_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func requireLibrarySymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("create symlink %q: %v", link, err)
	}
}

func ptrTime(t time.Time) *time.Time {
	return &t
}

func TestCalculateStatus(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		cinemas  *time.Time
		digital  *time.Time
		physical *time.Time
		want     domain.MovieStatus
	}{
		{
			name: "no dates returns tba",
			want: domain.MovieStatusTBA,
		},
		{
			name:     "future dates return announced",
			cinemas:  ptrTime(now.Add(10 * 24 * time.Hour)),
			digital:  ptrTime(now.Add(60 * 24 * time.Hour)),
			physical: ptrTime(now.Add(90 * 24 * time.Hour)),
			want:     domain.MovieStatusAnnounced,
		},
		{
			name:    "past inCinemas without digital or physical returns inCinemas",
			cinemas: ptrTime(now.Add(-5 * 24 * time.Hour)),
			digital: ptrTime(now.Add(30 * 24 * time.Hour)),
			want:    domain.MovieStatusInCinemas,
		},
		{
			name:    "exact inCinemas timestamp returns inCinemas",
			cinemas: ptrTime(now),
			want:    domain.MovieStatusInCinemas,
		},
		{
			name:    "digital release at now returns released",
			cinemas: ptrTime(now.Add(-45 * 24 * time.Hour)),
			digital: ptrTime(now),
			want:    domain.MovieStatusReleased,
		},
		{
			name:     "past physical release returns released",
			cinemas:  ptrTime(now.Add(-100 * 24 * time.Hour)),
			physical: ptrTime(now.Add(-2 * 24 * time.Hour)),
			want:     domain.MovieStatusReleased,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := library.CalculateStatus(tc.cinemas, tc.digital, tc.physical, now)
			if got != tc.want {
				t.Fatalf("CalculateStatus() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestIsAvailable(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name  string
		movie domain.Movie
		delay int
		want  bool
	}{
		{
			name:  "tba always available even with positive delay",
			movie: domain.Movie{MinimumAvailability: domain.MovieStatusTBA},
			delay: 30,
			want:  true,
		},
		{
			name: "announced always available even with future dates",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusAnnounced,
				InCinemas:           ptrTime(now.Add(180 * 24 * time.Hour)),
			},
			delay: 14,
			want:  true,
		},
		{
			name: "inCinemas available when past and delay 0",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusInCinemas,
				InCinemas:           ptrTime(now.Add(-1 * 24 * time.Hour)),
			},
			delay: 0,
			want:  true,
		},
		{
			name: "inCinemas unavailable when positive delay not elapsed",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusInCinemas,
				InCinemas:           ptrTime(now.Add(-2 * 24 * time.Hour)),
			},
			delay: 7,
			want:  false,
		},
		{
			name: "inCinemas available early with negative delay",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusInCinemas,
				InCinemas:           ptrTime(now.Add(5 * 24 * time.Hour)),
			},
			delay: -7,
			want:  true,
		},
		{
			name: "inCinemas with missing inCinemas falls back to digital release",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusInCinemas,
				DigitalRelease:      ptrTime(now.Add(-1 * 24 * time.Hour)),
			},
			delay: 0,
			want:  true,
		},
		{
			name: "released uses earliest of digital and physical",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusReleased,
				DigitalRelease:      ptrTime(now.Add(-3 * 24 * time.Hour)),
				PhysicalRelease:     ptrTime(now.Add(10 * 24 * time.Hour)),
			},
			delay: 2,
			want:  true,
		},
		{
			name: "released unavailable when positive delay exceeds digital age",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusReleased,
				DigitalRelease:      ptrTime(now.Add(-3 * 24 * time.Hour)),
				PhysicalRelease:     ptrTime(now.Add(10 * 24 * time.Hour)),
			},
			delay: 5,
			want:  false,
		},
		{
			name: "released available early with negative delay",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusReleased,
				DigitalRelease:      ptrTime(now.Add(3 * 24 * time.Hour)),
			},
			delay: -4,
			want:  true,
		},
		{
			name: "released falls back to inCinemas + 90 days when digital and physical missing (89d -> false)",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusReleased,
				InCinemas:           ptrTime(now.Add(-89 * 24 * time.Hour)),
			},
			delay: 0,
			want:  false,
		},
		{
			name: "released falls back to inCinemas + 90 days when digital and physical missing (90d -> true)",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusReleased,
				InCinemas:           ptrTime(now.Add(-90 * 24 * time.Hour)),
			},
			delay: 0,
			want:  true,
		},
		{
			name: "released 90d fallback respects negative delay",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusReleased,
				InCinemas:           ptrTime(now.Add(-85 * 24 * time.Hour)),
			},
			delay: -5,
			want:  true,
		},
		{
			name: "released with no dates returns false",
			movie: domain.Movie{
				MinimumAvailability: domain.MovieStatusReleased,
			},
			delay: -30,
			want:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := library.IsAvailable(tc.movie, tc.delay, now)
			if got != tc.want {
				t.Fatalf("IsAvailable() = %v, want %v", got, tc.want)
			}
		})
	}
}

func setupLibraryFixture(t *testing.T) (*store.Store, *library.Service, *atomic.Int32, string, int64, int64, int64) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})

	rootDir := filepath.Join(t.TempDir(), "movies")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatalf("MkdirAll rootDir: %v", err)
	}
	nowStr := time.Now().UTC().Format(time.RFC3339)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}

	profile, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:       "HD-1080p",
		Cutoff:     7,
		ItemsJson:  `[]`,
		LanguageID: 1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	tag1, err := st.WriteQueries().CreateTag(ctx, "4k")
	if err != nil {
		t.Fatalf("CreateTag 1: %v", err)
	}
	tag2, err := st.WriteQueries().CreateTag(ctx, "sci-fi")
	if err != nil {
		t.Fatalf("CreateTag 2: %v", err)
	}

	var version atomic.Int32
	version.Store(1)

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/603":
			if version.Load() == 1 {
				_, _ = w.Write([]byte(`{
					"id": 603,
					"imdb_id": "tt0133093",
					"title": "The Matrix",
					"original_title": "The Matrix",
					"original_language": "en",
					"overview": "Original overview",
					"release_date": "1999-03-31",
					"runtime": 136,
					"popularity": 88.5,
					"vote_average": 8.2,
					"vote_count": 20000,
					"genres": [{"id": 28, "name": "Action"}],
					"production_companies": [{"id": 79, "name": "Village Roadshow"}],
					"belongs_to_collection": {"id": 2344, "name": "The Matrix Collection"},
					"alternative_titles": {"titles": [{"iso_3166_1": "US", "title": "Matrix"}]},
					"translations": {"translations": [{"iso_639_1": "fr", "data": {"title": "La Matrice"}}]},
					"release_dates": {"results": [{"iso_3166_1": "US", "release_dates": [
						{"certification": "R", "release_date": "1999-03-31T00:00:00Z", "type": 3},
						{"certification": "R", "release_date": "2001-05-01T00:00:00Z", "type": 4}
					]}]}
				}`))
			} else {
				_, _ = w.Write([]byte(`{
					"id": 603,
					"imdb_id": "tt0133093",
					"title": "The Matrix",
					"original_title": "The Matrix",
					"original_language": "en",
					"overview": "Updated overview v2",
					"release_date": "1999-03-31",
					"runtime": 136,
					"popularity": 99.1,
					"vote_average": 8.7,
					"vote_count": 25000,
					"genres": [{"id": 28, "name": "Action"}, {"id": 878, "name": "Science Fiction"}],
					"production_companies": [{"id": 79, "name": "Village Roadshow"}],
					"belongs_to_collection": {"id": 2344, "name": "The Matrix Collection"},
					"alternative_titles": {"titles": [{"iso_3166_1": "DE", "title": "Der Matrix"}]},
					"release_dates": {"results": [{"iso_3166_1": "US", "release_dates": [
						{"certification": "R", "release_date": "1999-03-31T00:00:00Z", "type": 3},
						{"certification": "R", "release_date": "2001-05-01T00:00:00Z", "type": 4}
					]}]}
				}`))
			}
		case "/find/tt0133093":
			_, _ = w.Write([]byte(`{"movie_results": [{"id": 603, "title": "The Matrix", "release_date": "1999-03-31"}]}`))
		case "/search/movie":
			_, _ = w.Write([]byte(`{"results": [
				{"id": 603, "title": "The Matrix", "release_date": "1999-03-31"},
				{"id": 604, "title": "The Matrix Reloaded", "release_date": "2003-05-15"}
			]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(tmdbSrv.Close)

	omdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"Response": "True",
			"imdbRating": "8.7",
			"imdbVotes": "2,100,000",
			"Ratings": [{"Source": "Rotten Tomatoes", "Value": "83%"}]
		}`))
	}))
	t.Cleanup(omdbSrv.Close)

	fixedNow := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	tmdbClient := metadata.NewTMDBClient(metadata.TMDBConfig{
		BaseURL:     tmdbSrv.URL,
		APIKey:      "test-tmdb-key",
		RateLimiter: metadata.NewRateLimiter(100, 20),
		Now:         func() time.Time { return fixedNow },
	})
	cachedProvider := metadata.NewCachedProvider(tmdbClient, st, metadata.CacheConfig{
		Now: func() time.Time { return fixedNow },
	})
	enricher := metadata.NewOMDbEnricher(metadata.OMDbConfig{
		APIKey:  "test-omdb-key",
		BaseURL: omdbSrv.URL,
	})

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Provider:  cachedProvider,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
		Enricher:  enricher,
		Now:       func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	return st, svc, &version, rootDir, profile.ID, tag1.ID, tag2.ID
}

func TestLibraryServiceLifecycle(t *testing.T) {
	ctx := context.Background()
	st, svc, version, rootDir, profileID, tag1ID, tag2ID := setupLibraryFixture(t)

	// 1. Lookup before adding (tmdb:, imdb:, bare tt, free-text)
	byTMDB, err := svc.Lookup(ctx, "tmdb:603")
	if err != nil || len(byTMDB) != 1 || byTMDB[0].TMDBID != 603 || byTMDB[0].ID != 0 {
		t.Fatalf("Lookup tmdb:603 failed: %+v, err=%v", byTMDB, err)
	}
	byIMDBPrefix, err := svc.Lookup(ctx, "imdb:tt0133093")
	if err != nil || len(byIMDBPrefix) != 1 || byIMDBPrefix[0].TMDBID != 603 {
		t.Fatalf("Lookup imdb:tt0133093 failed: %+v, err=%v", byIMDBPrefix, err)
	}
	byBareIMDB, err := svc.Lookup(ctx, "tt0133093")
	if err != nil || len(byBareIMDB) != 1 || byBareIMDB[0].TMDBID != 603 {
		t.Fatalf("Lookup bare tt0133093 failed: %+v, err=%v", byBareIMDB, err)
	}

	// 2. AddMovie persists movie, alt titles, tags, and path
	added, err := svc.AddMovie(ctx, library.AddMovieRequest{
		TMDBID:              603,
		QualityProfileID:    profileID,
		RootFolderPath:      rootDir,
		MinimumAvailability: domain.MovieStatusReleased,
		Monitored:           true,
		Tags:                []int64{tag1ID, tag2ID},
	})
	if err != nil {
		t.Fatalf("AddMovie: %v", err)
	}

	wantPath := filepath.Join(rootDir, "The Matrix (1999)")
	if added.ID <= 0 || added.Path != wantPath {
		t.Fatalf("unexpected added movie ID=%d Path=%q (want %q)", added.ID, added.Path, wantPath)
	}
	if added.Status != domain.MovieStatusReleased || added.CleanTitle != "thematrix" || added.SortTitle != "matrix, the" {
		t.Fatalf("unexpected derived fields: status=%s clean=%q sort=%q", added.Status, added.CleanTitle, added.SortTitle)
	}
	if len(added.AlternateTitles) != 2 || len(added.Tags) != 2 {
		t.Fatalf("expected 2 alt titles and 2 tags, got alts=%d tags=%d", len(added.AlternateTitles), len(added.Tags))
	}
	if added.Ratings.IMDb == nil || added.Ratings.RottenTomatoes == nil {
		t.Fatalf("expected OMDb enrichment on AddMovie, got %+v", added.Ratings)
	}

	// Duplicate TMDB ID is rejected with ErrMovieAlreadyExists
	if _, err := svc.AddMovie(ctx, library.AddMovieRequest{
		TMDBID:           603,
		QualityProfileID: profileID,
		RootFolderPath:   rootDir,
	}); !errors.Is(err, library.ErrMovieAlreadyExists) {
		t.Fatalf("expected ErrMovieAlreadyExists, got %v", err)
	}

	// Invalid root folder rejected
	if _, err := svc.AddMovie(ctx, library.AddMovieRequest{
		TMDBID:           604,
		QualityProfileID: profileID,
		RootFolderPath:   "relative/path",
	}); !errors.Is(err, library.ErrInvalidRootFolder) {
		t.Fatalf("expected ErrInvalidRootFolder for relative path, got %v", err)
	}

	// 3. Free-text Lookup annotates existing movie (603) and leaves non-added (604) unannotated
	searchRes, err := svc.Lookup(ctx, "The Matrix")
	if err != nil || len(searchRes) != 2 {
		t.Fatalf("Lookup text failed: %+v, err=%v", searchRes, err)
	}
	if searchRes[0].ID != added.ID || searchRes[0].Path != wantPath || !searchRes[0].Monitored {
		t.Fatalf("expected local annotation on search result 0, got %+v", searchRes[0])
	}
	if searchRes[1].ID != 0 || searchRes[1].Path != "" {
		t.Fatalf("expected unannotated search result 1, got %+v", searchRes[1])
	}

	// 4. GetMovie, GetMovieByTMDB, ListMovies, UpdateMovie
	byID, err := svc.GetMovie(ctx, added.ID)
	if err != nil || byID.TMDBID != 603 {
		t.Fatalf("GetMovie: %+v, err=%v", byID, err)
	}
	byTMDBRecord, err := svc.GetMovieByTMDB(ctx, 603)
	if err != nil || byTMDBRecord.ID != added.ID {
		t.Fatalf("GetMovieByTMDB: %+v, err=%v", byTMDBRecord, err)
	}
	all, err := svc.ListMovies(ctx)
	if err != nil || len(all) != 1 || len(all[0].Tags) != 2 || len(all[0].AlternateTitles) != 2 {
		t.Fatalf("ListMovies: %+v, err=%v", all, err)
	}

	byID.Monitored = false
	byID.MinimumAvailability = domain.MovieStatusInCinemas
	byID.Tags = []int64{tag1ID}
	updated, err := svc.UpdateMovie(ctx, *byID)
	if err != nil {
		t.Fatalf("UpdateMovie: %v", err)
	}
	if updated.Monitored || updated.MinimumAvailability != domain.MovieStatusInCinemas || len(updated.Tags) != 1 || updated.Tags[0] != tag1ID {
		t.Fatalf("unexpected updated movie: %+v", updated)
	}

	// 5. RefreshMovie bypasses fresh cache, updates metadata, replaces alt titles, updates last_info_sync
	version.Store(2)
	refreshed, err := svc.RefreshMovie(ctx, added.ID)
	if err != nil {
		t.Fatalf("RefreshMovie: %v", err)
	}
	if refreshed.Overview != "Updated overview v2" || len(refreshed.Genres) != 2 {
		t.Fatalf("expected refreshed metadata, got overview=%q genres=%+v", refreshed.Overview, refreshed.Genres)
	}
	if len(refreshed.AlternateTitles) != 1 || refreshed.AlternateTitles[0].Title != "Der Matrix" {
		t.Fatalf("expected replaced alt titles [Der Matrix], got %+v", refreshed.AlternateTitles)
	}
	if refreshed.LastInfoSync == nil || refreshed.Monitored {
		t.Fatalf("expected LastInfoSync set and local Monitored=false preserved, got %+v", refreshed)
	}

	// 6. DeleteMovie safely refuses path escape and otherwise deletes files + adds import exclusion
	outsideDir := filepath.Join(t.TempDir(), "escape")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("MkdirAll outsideDir: %v", err)
	}
	escapeLink := filepath.Join(rootDir, "The Matrix (1999)")
	requireLibrarySymlink(t, outsideDir, escapeLink)
	if err := svc.DeleteMovie(ctx, added.ID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("expected ErrPathOutsideAllowedRoot when movie path symlinks outside root, got %v", err)
	}
	// Replace symlink with real movie dir and test safe deletion + import exclusion
	if err := os.Remove(escapeLink); err != nil {
		t.Fatalf("Remove symlink: %v", err)
	}
	if err := os.MkdirAll(escapeLink, 0o755); err != nil {
		t.Fatalf("MkdirAll real movie dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(escapeLink, "matrix.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if err := svc.DeleteMovie(ctx, added.ID, library.DeleteOptions{
		DeleteFiles:        true,
		AddImportExclusion: true,
	}); err != nil {
		t.Fatalf("DeleteMovie: %v", err)
	}
	if _, err := os.Stat(escapeLink); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected movie folder deleted, stat err=%v", err)
	}
	if _, err := svc.GetMovie(ctx, added.ID); !errors.Is(err, library.ErrMovieNotFound) {
		t.Fatalf("expected ErrMovieNotFound after DeleteMovie, got %v", err)
	}
	excl, err := st.ReadQueries().GetImportExclusionByTMDBID(ctx, 603)
	if err != nil || excl.TmdbID != 603 || !strings.EqualFold(excl.MovieTitle, "The Matrix") {
		t.Fatalf("expected import exclusion created, got %+v, err=%v", excl, err)
	}
	if _, err := st.ReadQueries().GetMovieByTMDBID(ctx, 603); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected movie deleted from SQLite, got err=%v", err)
	}
}

func TestMovieDeleteAndUpdateRestrictedToConfiguredRootFolders(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "telecine-roots.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	rootDir := filepath.Join(t.TempDir(), "movies")
	outsideDir := filepath.Join(t.TempDir(), "outside-victim")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatalf("MkdirAll rootDir: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("MkdirAll outsideDir: %v", err)
	}
	victimFile := filepath.Join(outsideDir, "precious.txt")
	if err := os.WriteFile(victimFile, []byte("do-not-delete"), 0o644); err != nil {
		t.Fatalf("WriteFile victimFile: %v", err)
	}

	nowStr := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:       "HD-1080p",
		Cutoff:     7,
		ItemsJson:  `[]`,
		LanguageID: 1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              999001,
		Title:               "Boundary Test",
		OriginalTitle:       "Boundary Test",
		SortTitle:           "boundary test",
		CleanTitle:          "boundarytest",
		Year:                2024,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                filepath.Join(rootDir, "Boundary Test (2024)"),
		RootFolderPath:      rootDir,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	loaded, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}

	volumeRoot := filepath.VolumeName(outsideDir) + string(filepath.Separator)

	// UpdateMovie must reject volume root + outside Path when root folders are configured.
	badRoot := *loaded
	badRoot.RootFolderPath = volumeRoot
	badRoot.Path = outsideDir
	if _, err := svc.UpdateMovie(ctx, badRoot); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("UpdateMovie with rootFolderPath=%q expected ErrPathOutsideAllowedRoot, got %v", volumeRoot, err)
	}

	// UpdateMovie must reject empty RootFolderPath + outside Path when root folders are configured.
	emptyRoot := *loaded
	emptyRoot.RootFolderPath = ""
	emptyRoot.Path = outsideDir
	if _, err := svc.UpdateMovie(ctx, emptyRoot); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("UpdateMovie with empty rootFolderPath expected ErrPathOutsideAllowedRoot, got %v", err)
	}

	// Even if SQLite row already contains volume root and path=outsideDir,
	// DeleteMovie(DeleteFiles: true) must refuse deletion outside configured root folders.
	if _, err := st.WriterDB().ExecContext(ctx, `UPDATE movies SET root_folder_path = ?, path = ? WHERE id = ?`, volumeRoot, outsideDir, movieRow.ID); err != nil {
		t.Fatalf("corrupt movie row: %v", err)
	}
	if err := svc.DeleteMovie(ctx, movieRow.ID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("DeleteMovie expected ErrPathOutsideAllowedRoot, got %v", err)
	}
	if _, err := os.Stat(victimFile); err != nil {
		t.Fatalf("expected outside victim file intact after refused DeleteMovie, err=%v", err)
	}
}

func TestDeleteMovieProtectsNestedConfiguredRoots(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "telecine-nested.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	parentRoot := filepath.Join(tmp, "library")
	childRoot := filepath.Join(parentRoot, "kids")
	nestedSub := filepath.Join(parentRoot, "archive")
	grandchildRoot := filepath.Join(nestedSub, "4k")
	for _, d := range []string{parentRoot, childRoot, nestedSub, grandchildRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	childSentinel := filepath.Join(childRoot, "keep-child.mkv")
	if err := os.WriteFile(childSentinel, []byte("precious-kids"), 0o600); err != nil {
		t.Fatal(err)
	}
	grandchildSentinel := filepath.Join(grandchildRoot, "keep-4k.mkv")
	if err := os.WriteFile(grandchildSentinel, []byte("precious-4k"), 0o600); err != nil {
		t.Fatal(err)
	}

	nowStr := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	for _, rfPath := range []string{parentRoot, childRoot, grandchildRoot} {
		if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
			Path:       rfPath,
			Accessible: 1,
			CreatedAt:  nowStr,
			UpdatedAt:  nowStr,
		}); err != nil {
			t.Fatalf("CreateRootFolder(%q): %v", rfPath, err)
		}
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:       "HD-1080p",
		Cutoff:     7,
		ItemsJson:  `[]`,
		LanguageID: 1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	// Case 1: Movie path equals nested child root while parentRoot sorts first in ListRootFolders.
	movieEqualChild, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              888001,
		Title:               "Nested Child Target",
		OriginalTitle:       "Nested Child Target",
		SortTitle:           "nested child target",
		CleanTitle:          "nestedchildtarget",
		Year:                2024,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                childRoot,
		RootFolderPath:      childRoot,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie equal child: %v", err)
	}

	// Case 2: Movie path is an ancestor directory containing grandchildRoot.
	movieContainsRoot, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              888002,
		Title:               "Ancestor Target",
		OriginalTitle:       "Ancestor Target",
		SortTitle:           "ancestor target",
		CleanTitle:          "ancestortarget",
		Year:                2024,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                nestedSub,
		RootFolderPath:      parentRoot,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie ancestor: %v", err)
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if err := svc.DeleteMovie(ctx, movieEqualChild.ID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("DeleteMovie targeting nested child root expected ErrPathOutsideAllowedRoot, got %v", err)
	}
	if _, err := os.Stat(childSentinel); err != nil {
		t.Fatalf("nested child root contents were deleted: %v", err)
	}

	if err := svc.DeleteMovie(ctx, movieContainsRoot.ID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("DeleteMovie targeting ancestor of nested root expected ErrPathOutsideAllowedRoot, got %v", err)
	}
	if _, err := os.Stat(grandchildSentinel); err != nil {
		t.Fatalf("grandchild root contents were deleted: %v", err)
	}

	t.Run("stored root is protected after unconfiguring it", func(t *testing.T) {
		root, err := st.ReadQueries().GetRootFolderByPath(ctx, childRoot)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.WriteQueries().DeleteRootFolder(ctx, root.ID); err != nil {
			t.Fatal(err)
		}
		if err := svc.DeleteMovie(ctx, movieEqualChild.ID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
			t.Fatalf("DeleteMovie targeting stored root = %v, want ErrPathOutsideAllowedRoot", err)
		}
		if _, _, err := svc.ValidateStoredMovieMove(ctx, movieEqualChild.ID, childRoot, filepath.Join(parentRoot, "Moved")); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
			t.Fatalf("movie move targeting stored root = %v, want ErrPathOutsideAllowedRoot", err)
		}
		if _, err := os.Stat(childSentinel); err != nil {
			t.Fatalf("stored root contents were not preserved: %v", err)
		}
	})
}

func TestUpdateMovieAndValidateMoveRejectSymlinkedDestinationParent(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "telecine-move.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	rootDir := filepath.Join(tmp, "movies")
	outsideDir := filepath.Join(tmp, "outside")
	oldMovieDir := filepath.Join(rootDir, "Arrival (2016)")
	for _, d := range []string{rootDir, outsideDir, oldMovieDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Symlink inside rootDir pointing outside rootDir.
	symlinkParent := filepath.Join(rootDir, "escaped-parent")
	requireLibrarySymlink(t, outsideDir, symlinkParent)

	nowStr := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:       "HD-1080p",
		Cutoff:     7,
		ItemsJson:  `[]`,
		LanguageID: 1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              777001,
		Title:               "Arrival",
		OriginalTitle:       "Arrival",
		SortTitle:           "arrival",
		CleanTitle:          "arrival",
		Year:                2016,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                oldMovieDir,
		RootFolderPath:      rootDir,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	loaded, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}

	// Destination with missing tail under a symlinked parent pointing outside rootDir.
	escapedDest := filepath.Join(symlinkParent, "Arrival (2016)")
	badUpdate := *loaded
	badUpdate.Path = escapedDest
	if _, err := svc.UpdateMovie(ctx, badUpdate); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("UpdateMovie with symlinked parent expected ErrPathOutsideAllowedRoot, got %v", err)
	}

	// ValidateMovieMove must reject both escaped destination and escaped/root source.
	if _, _, err := svc.ValidateMovieMove(ctx, oldMovieDir, escapedDest); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("ValidateMovieMove escaped dest expected ErrPathOutsideAllowedRoot, got %v", err)
	}
	if _, _, err := svc.ValidateMovieMove(ctx, outsideDir, filepath.Join(rootDir, "Valid (2016)")); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("ValidateMovieMove outside src expected ErrPathOutsideAllowedRoot, got %v", err)
	}
	if _, _, err := svc.ValidateMovieMove(ctx, rootDir, filepath.Join(rootDir, "Valid (2016)")); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("ValidateMovieMove root src expected ErrPathOutsideAllowedRoot, got %v", err)
	}
	nestedDest := filepath.Join(oldMovieDir, "nested", "Arrival (2016)")
	if _, _, err := svc.ValidateMovieMove(ctx, oldMovieDir, nestedDest); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("ValidateMovieMove nested destination accepted: %v", err)
	}
	validDest := filepath.Join(rootDir, "Arrival Renamed (2016)")
	if _, _, err := svc.ValidateMovieMove(ctx, oldMovieDir, validDest); err != nil {
		t.Fatalf("ValidateMovieMove valid move failed: %v", err)
	}

	alias := filepath.Join(outsideDir, "library-alias")
	requireLibrarySymlink(t, rootDir, alias)
	aliasedUpdate := *loaded
	aliasedUpdate.Path = filepath.Join(alias, filepath.Base(validDest))
	updated, err := svc.UpdateMovie(ctx, aliasedUpdate)
	if err != nil {
		t.Fatal(err)
	}
	realRoot, err := filepath.EvalSymlinks(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(realRoot, filepath.Base(validDest)); updated.Path != want {
		t.Fatalf("UpdateMovie stored %q, want resolved in-root path %q", updated.Path, want)
	}

	t.Run("external symlink leaf is not a media path", func(t *testing.T) {
		leaf := filepath.Join(outsideDir, "movie-alias")
		requireLibrarySymlink(t, oldMovieDir, leaf)
		update := *updated
		update.Path = leaf
		if _, err := svc.UpdateMovie(ctx, update); !errors.Is(err, importer.ErrPathTraversal) {
			t.Fatalf("UpdateMovie with external symlink leaf = %v, want ErrPathTraversal", err)
		}
		current, err := svc.GetMovie(ctx, updated.ID)
		if err != nil || current.Path != updated.Path {
			t.Fatalf("rejected update did not preserve the stored path: %+v, %v", current, err)
		}
	})
}

func TestDeleteAndUpdateMovieRejectCaseInsensitiveNestedRoot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// Detect whether temp filesystem is case-insensitive.
	probeUpper := filepath.Join(tmp, "CaseProbeDir")
	if err := os.MkdirAll(probeUpper, 0o755); err != nil {
		t.Fatal(err)
	}
	infoUpper, err := os.Stat(probeUpper)
	if err != nil {
		t.Fatal(err)
	}
	infoLower, err := os.Stat(filepath.Join(tmp, "caseprobedir"))
	if err != nil || !os.SameFile(infoUpper, infoLower) {
		t.Skip("temp volume is case-sensitive")
	}

	parentRoot := filepath.Join(tmp, "MoviesParent")
	nestedRoot := filepath.Join(parentRoot, "NestedRoot")
	deepSubDir := filepath.Join(parentRoot, "DeepSub")
	deepNestedRoot := filepath.Join(deepSubDir, "InnerRoot")
	for _, d := range []string{parentRoot, nestedRoot, deepNestedRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sentinel := filepath.Join(nestedRoot, "KEEP_ME.txt")
	if err := os.WriteFile(sentinel, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	deepSentinel := filepath.Join(deepNestedRoot, "DEEP_KEEP.txt")
	if err := os.WriteFile(deepSentinel, []byte("deep-precious"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	for _, root := range []string{parentRoot, nestedRoot, deepNestedRoot} {
		if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
			Path:       root,
			Accessible: 1,
			CreatedAt:  nowStr,
			UpdatedAt:  nowStr,
		}); err != nil {
			t.Fatalf("CreateRootFolder(%q): %v", root, err)
		}
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	// Differently cased spelling of nestedRoot under parentRoot.
	wrongCaseNested := filepath.Join(parentRoot, "nestedroot")
	wrongCaseAncestor := filepath.Join(parentRoot, "deepsub")

	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              991001,
		ImdbID:              "tt991001",
		Title:               "Case Target",
		OriginalTitle:       "Case Target",
		SortTitle:           "case target",
		CleanTitle:          "casetarget",
		Year:                2024,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                wrongCaseNested,
		RootFolderPath:      parentRoot,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// DeleteMovie(DeleteFiles: true) must refuse targeting the differently-cased nested root.
	if err := svc.DeleteMovie(ctx, movieRow.ID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("DeleteMovie on differently-cased nested root error = %v, want ErrPathOutsideAllowedRoot", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("sentinel inside nested root was deleted: %v", err)
	}

	// UpdateMovie must also reject both the differently-cased nested root and a differently-cased ancestor.
	loaded, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	badUpdate := *loaded
	badUpdate.Path = wrongCaseNested
	if _, err := svc.UpdateMovie(ctx, badUpdate); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("UpdateMovie to differently-cased nested root error = %v, want ErrPathOutsideAllowedRoot", err)
	}
	badAncestor := *loaded
	badAncestor.Path = wrongCaseAncestor
	if _, err := svc.UpdateMovie(ctx, badAncestor); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("UpdateMovie to differently-cased ancestor of nested root error = %v, want ErrPathOutsideAllowedRoot", err)
	}
	if _, err := os.Stat(deepSentinel); err != nil {
		t.Fatalf("deep sentinel must survive: %v", err)
	}
}

func TestUpdateMovieRejectsRelativePathResolvingUnderRoot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	movieDir := filepath.Join(rootDir, "Arrival (2016)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              991002,
		ImdbID:              "tt991002",
		Title:               "Arrival",
		OriginalTitle:       "Arrival",
		SortTitle:           "arrival",
		CleanTitle:          "arrival",
		Year:                2016,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                movieDir,
		RootFolderPath:      rootDir,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Change working directory to rootDir so a relative path resolves underneath rootDir via filepath.Abs.
	t.Chdir(rootDir)

	loaded, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	relUpdate := *loaded
	relUpdate.Path = "Arrival (2016)"
	if _, err := svc.UpdateMovie(ctx, relUpdate); !errors.Is(err, library.ErrInvalidRootFolder) {
		t.Fatalf("UpdateMovie with relative path resolving under root error = %v, want ErrInvalidRootFolder", err)
	}

	after, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie after rejected update: %v", err)
	}
	if after.Path != movieDir {
		t.Fatalf("movie path changed to %q, want %q", after.Path, movieDir)
	}
}

func TestDeleteAndMoveRejectMovieDirContainingRootSymlink(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	parentRoot := filepath.Join(tmp, "movies")
	movieDir := filepath.Join(parentRoot, "Container (2024)")
	externalMedia := filepath.Join(tmp, "external-storage")
	for _, d := range []string{movieDir, externalMedia} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sentinel := filepath.Join(externalMedia, "SENTINEL.mkv")
	if err := os.WriteFile(sentinel, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Register a second root whose configured path is a symlink inside movieDir pointing elsewhere.
	symlinkRoot := filepath.Join(movieDir, "linked-root")
	requireLibrarySymlink(t, externalMedia, symlinkRoot)

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	for _, root := range []string{parentRoot, symlinkRoot} {
		if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
			Path:       root,
			Accessible: 1,
			CreatedAt:  nowStr,
			UpdatedAt:  nowStr,
		}); err != nil {
			t.Fatalf("CreateRootFolder(%q): %v", root, err)
		}
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              991003,
		ImdbID:              "tt991003",
		Title:               "Container",
		OriginalTitle:       "Container",
		SortTitle:           "container",
		CleanTitle:          "container",
		Year:                2024,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                movieDir,
		RootFolderPath:      parentRoot,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Deleting movieDir must be refused because it would unlink symlinkRoot.
	if err := svc.DeleteMovie(ctx, movieRow.ID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("DeleteMovie targeting dir containing symlink root error = %v, want ErrPathOutsideAllowedRoot", err)
	}
	if _, err := os.Lstat(symlinkRoot); err != nil {
		t.Fatalf("configured root symlink %q was removed: %v", symlinkRoot, err)
	}

	// Moving movieDir must also be refused because it would relocate symlinkRoot.
	movedDest := filepath.Join(parentRoot, "Moved Container (2024)")
	if _, _, err := svc.ValidateMovieMove(ctx, movieDir, movedDest); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("ValidateMovieMove targeting dir containing symlink root error = %v, want ErrPathOutsideAllowedRoot", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("external media sentinel missing: %v", err)
	}
}

func TestValidateMovieMovePreservesTrailingSpaceOverUnspacedSibling(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	unspacedDir := filepath.Join(rootDir, "Film")
	spacedDir := filepath.Join(rootDir, "Film ")
	for _, d := range []string{unspacedDir, spacedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	unspacedInfo, err := os.Stat(unspacedDir)
	if err != nil {
		t.Fatalf("stat unspacedDir: %v", err)
	}
	spacedInfo, err := os.Stat(spacedDir)
	if err != nil {
		t.Fatalf("stat spacedDir: %v", err)
	}
	if os.SameFile(unspacedInfo, spacedInfo) {
		t.Skip("filesystem does not distinguish trailing-space sibling directories")
	}
	if err := os.WriteFile(filepath.Join(unspacedDir, "unspaced.mkv"), []byte("unspaced"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spacedDir, "spaced.mkv"), []byte("spaced"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	spacedDest := filepath.Join(rootDir, "Moved Film ")
	resolvedOld, resolvedNew, err := svc.ValidateMovieMove(ctx, spacedDir, spacedDest)
	if err != nil {
		t.Fatalf("ValidateMovieMove trailing space failed: %v", err)
	}
	if filepath.Base(resolvedOld) != "Film " {
		t.Fatalf("resolvedOld = %q (base %q), want base %q", resolvedOld, filepath.Base(resolvedOld), "Film ")
	}
	if filepath.Base(resolvedNew) != "Moved Film " {
		t.Fatalf("resolvedNew = %q (base %q), want base %q", resolvedNew, filepath.Base(resolvedNew), "Moved Film ")
	}
	if err := os.Rename(resolvedOld, resolvedNew); err != nil {
		t.Fatalf("Rename(%q, %q): %v", resolvedOld, resolvedNew, err)
	}
	if _, err := os.Stat(filepath.Join(unspacedDir, "unspaced.mkv")); err != nil {
		t.Fatalf("unspaced sibling directory was unexpectedly affected: %v", err)
	}
	if _, err := os.Stat(filepath.Join(spacedDest, "spaced.mkv")); err != nil {
		t.Fatalf("spaced destination missing moved file: %v", err)
	}
}

func TestUpdateMovieRejectsLeadingSpaceRelativePathResolvingUnderRoot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	movieDir := filepath.Join(rootDir, "Arrival (2016)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}
	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              991004,
		ImdbID:              "tt991004",
		Title:               "Arrival",
		OriginalTitle:       "Arrival",
		SortTitle:           "arrival",
		CleanTitle:          "arrival",
		Year:                2016,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                movieDir,
		RootFolderPath:      rootDir,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// From rootDir as cwd, " /Arrival (2016)" is relative on disk ("<rootDir>/ /Arrival (2016)")
	// even though strings.TrimSpace(" /Arrival (2016)") starts with '/'.
	t.Chdir(rootDir)

	loaded, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	badUpdate := *loaded
	badUpdate.Path = " /Arrival (2016)"
	if _, err := svc.UpdateMovie(ctx, badUpdate); !errors.Is(err, library.ErrInvalidRootFolder) {
		t.Fatalf("UpdateMovie with leading-space relative path error = %v, want ErrInvalidRootFolder", err)
	}

	after, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie after rejected update: %v", err)
	}
	if after.Path != movieDir {
		t.Fatalf("movie path changed to %q, want %q", after.Path, movieDir)
	}
}

func TestDeleteMoveUpdateProtectIntermediateLinksInRootSymlinkChain(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	parentRoot := filepath.Join(tmp, "movies")
	movieDir := filepath.Join(parentRoot, "ChainHolder (2024)")
	siblingDir := filepath.Join(parentRoot, "Unaffected (2024)")
	linksDir := filepath.Join(tmp, "links")
	externalMedia := filepath.Join(tmp, "external-storage")
	for _, d := range []string{movieDir, siblingDir, linksDir, externalMedia} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sentinel := filepath.Join(externalMedia, "SENTINEL.mkv")
	if err := os.WriteFile(sentinel, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a multi-hop symlink chain for a second configured root:
	//   links/chain-root -> movies/ChainHolder (2024)/mid-hop -> external-storage
	// Deleting or moving movieDir would break links/chain-root even though neither
	// links/chain-root nor external-storage lives inside movieDir.
	midHop := filepath.Join(movieDir, "mid-hop")
	requireLibrarySymlink(t, externalMedia, midHop)
	chainRoot := filepath.Join(linksDir, "chain-root")
	requireLibrarySymlink(t, midHop, chainRoot)

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	for _, root := range []string{parentRoot, chainRoot} {
		if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
			Path:       root,
			Accessible: 1,
			CreatedAt:  nowStr,
			UpdatedAt:  nowStr,
		}); err != nil {
			t.Fatalf("CreateRootFolder(%q): %v", root, err)
		}
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              991005,
		ImdbID:              "tt991005",
		Title:               "ChainHolder",
		OriginalTitle:       "ChainHolder",
		SortTitle:           "chainholder",
		CleanTitle:          "chainholder",
		Year:                2024,
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                movieDir,
		RootFolderPath:      parentRoot,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Deleting movieDir must be refused because it would unlink midHop in chainRoot's symlink chain.
	if err := svc.DeleteMovie(ctx, movieRow.ID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("DeleteMovie targeting dir with intermediate root symlink error = %v, want ErrPathOutsideAllowedRoot", err)
	}
	if _, err := os.Lstat(midHop); err != nil {
		t.Fatalf("intermediate symlink %q was removed: %v", midHop, err)
	}
	if _, err := os.Stat(chainRoot); err != nil {
		t.Fatalf("configured root %q became unusable: %v", chainRoot, err)
	}

	// Moving movieDir must also be refused.
	movedDest := filepath.Join(parentRoot, "Moved ChainHolder (2024)")
	if _, _, err := svc.ValidateMovieMove(ctx, movieDir, movedDest); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("ValidateMovieMove targeting dir with intermediate root symlink error = %v, want ErrPathOutsideAllowedRoot", err)
	}

	// Updating a movie to point at movieDir must also be refused.
	loaded, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	if _, err := svc.UpdateMovie(ctx, *loaded); !errors.Is(err, importer.ErrPathOutsideAllowedRoot) {
		t.Fatalf("UpdateMovie targeting dir with intermediate root symlink error = %v, want ErrPathOutsideAllowedRoot", err)
	}

	// An unrelated sibling directory must still be allowed.
	movedSibling := filepath.Join(parentRoot, "Moved Unaffected (2024)")
	if _, _, err := svc.ValidateMovieMove(ctx, siblingDir, movedSibling); err != nil {
		t.Fatalf("ValidateMovieMove on unaffected sibling failed: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("external media sentinel missing: %v", err)
	}
}

func TestUpdateMovieRejectsRegularFileRoot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	validRoot := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(validRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	fileRoot := filepath.Join(tmp, "not-a-dir-root")
	if err := os.WriteFile(fileRoot, []byte("regular-file"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	for _, r := range []string{validRoot, fileRoot} {
		if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
			Path:       r,
			Accessible: 1,
			CreatedAt:  nowStr,
			UpdatedAt:  nowStr,
		}); err != nil {
			t.Fatalf("CreateRootFolder(%q): %v", r, err)
		}
	}

	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              70701,
		Title:               "Valid Movie",
		CleanTitle:          "valid movie",
		SortTitle:           "valid movie",
		Year:                2024,
		Path:                filepath.Join(validRoot, "Valid Movie (2024)"),
		RootFolderPath:      validRoot,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		Monitored:           1,
		MinimumAvailability: "released",
		Status:              "released",
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	loaded, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	loaded.RootFolderPath = fileRoot
	loaded.Path = filepath.Join(fileRoot, "Valid Movie (2024)")

	if _, err := svc.UpdateMovie(ctx, *loaded); !errors.Is(err, library.ErrInvalidRootFolder) {
		t.Fatalf("UpdateMovie under regular-file root error = %v, want ErrInvalidRootFolder", err)
	}

	reloaded, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie after rejected update: %v", err)
	}
	if reloaded.Path != filepath.Join(validRoot, "Valid Movie (2024)") {
		t.Fatalf("movie path mutated after rejected update: got %q", reloaded.Path)
	}
}

func TestDeleteMovieRefusesInRootSymlinkLeaf(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "movies")
	siblingDir := filepath.Join(rootDir, "Sibling Movie (2001)")
	if err := os.MkdirAll(siblingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	siblingSentinel := filepath.Join(siblingDir, "sibling.mkv")
	if err := os.WriteFile(siblingSentinel, []byte("keep-sibling"), 0o644); err != nil {
		t.Fatal(err)
	}

	symlinkMoviePath := filepath.Join(rootDir, "Target Movie (2002)")
	requireLibrarySymlink(t, siblingDir, symlinkMoviePath)

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
		Path:       rootDir,
		Accessible: 1,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}); err != nil {
		t.Fatalf("CreateRootFolder: %v", err)
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              70702,
		Title:               "Target Movie",
		CleanTitle:          "target movie",
		SortTitle:           "target movie",
		Year:                2002,
		Path:                symlinkMoviePath,
		RootFolderPath:      rootDir,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		Monitored:           1,
		MinimumAvailability: "released",
		Status:              "released",
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if err := svc.DeleteMovie(ctx, movieRow.ID, library.DeleteOptions{DeleteFiles: true}); !errors.Is(err, importer.ErrPathTraversal) {
		t.Fatalf("DeleteMovie on in-root symlink leaf error = %v, want ErrPathTraversal", err)
	}
	if _, err := os.Stat(siblingSentinel); err != nil {
		t.Fatalf("sibling movie file was deleted via symlink: %v", err)
	}
	if _, err := os.Lstat(symlinkMoviePath); err != nil {
		t.Fatalf("symlink leaf unexpectedly removed: %v", err)
	}
}

type movieRefreshProvider struct {
	metadata.Provider
	lookup func() (*domain.Movie, error)
}

func (p movieRefreshProvider) LookupTMDB(context.Context, int) (*domain.Movie, error) {
	return p.lookup()
}

func TestRefreshMoviePreservesPathEditedDuringMetadataLookup(t *testing.T) {
	ctx := context.Background()
	st, svc, _, root, profile, _, _ := setupLibraryFixture(t)
	movie, err := svc.AddMovie(ctx, library.AddMovieRequest{TMDBID: 603, QualityProfileID: profile, RootFolderPath: root})
	if err != nil {
		t.Fatal(err)
	}
	newRoot := filepath.Join(root, "new-library")
	if err := os.MkdirAll(newRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	updated := *movie
	updated.RootFolderPath = newRoot
	updated.Path = filepath.Join(newRoot, filepath.Base(movie.Path))
	fresh := *movie
	fresh.Overview = "Refreshed movie overview"
	refresher, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
		Provider: movieRefreshProvider{lookup: func() (*domain.Movie, error) {
			if _, err := svc.UpdateMovie(ctx, updated); err != nil {
				return nil, err
			}
			return &fresh, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	refreshed, err := refresher.RefreshMovie(ctx, movie.ID)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.Path != updated.Path || refreshed.RootFolderPath != updated.RootFolderPath || refreshed.Overview != fresh.Overview {
		t.Fatalf("refresh did not preserve the edited location and apply metadata: %+v", refreshed)
	}
}

func TestUpdateMovieRequiresImportCleanupBeforeChangingPath(t *testing.T) {
	ctx := context.Background()
	st, svc, _, root, profile, _, _ := setupLibraryFixture(t)
	movie, err := svc.AddMovie(ctx, library.AddMovieRequest{TMDBID: 603, QualityProfileID: profile, RootFolderPath: root})
	if err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("importer:pending_cleanup:movie:%d", movie.ID)
	if _, err := st.WriteQueries().UpsertSetting(ctx, sqlc.UpsertSettingParams{
		Key: key, ValueJson: `[{"id":"pending-move-source","kind":"source"}]`, UpdatedAt: time.Now().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	updated := *movie
	updated.Path = filepath.Join(root, "Matrix renamed")
	if _, err := svc.UpdateMovie(ctx, updated); !errors.Is(err, library.ErrInvalidRootFolder) || !strings.Contains(err.Error(), "retry pending import cleanup") {
		t.Fatalf("path update should require outstanding cleanup first, got %v", err)
	}
	current, err := svc.GetMovie(ctx, movie.ID)
	if err != nil || current.Path != movie.Path {
		t.Fatalf("rejected update changed the stored movie: %+v, %v", current, err)
	}
	current.Monitored = !current.Monitored
	if saved, err := svc.UpdateMovie(ctx, *current); err != nil || saved.Monitored != current.Monitored {
		t.Fatalf("pending cleanup should not block non-path edits: %+v, %v", saved, err)
	}
	if err := st.WriteQueries().DeleteSetting(ctx, key); err != nil {
		t.Fatal(err)
	}
	if saved, err := svc.UpdateMovie(ctx, updated); err != nil || saved.Path != updated.Path {
		t.Fatalf("path update should work after cleanup: %+v, %v", saved, err)
	}
}

type blockingRefreshProvider struct {
	onLookup func(ctx context.Context, tmdbID int) (*domain.Movie, error)
}

func (p *blockingRefreshProvider) Search(context.Context, string) ([]domain.Movie, error) {
	return nil, nil
}

func (p *blockingRefreshProvider) LookupTMDB(ctx context.Context, tmdbID int) (*domain.Movie, error) {
	return p.onLookup(ctx, tmdbID)
}

func (p *blockingRefreshProvider) LookupIMDB(context.Context, string) (*domain.Movie, error) {
	return nil, nil
}

func (p *blockingRefreshProvider) Collection(context.Context, int) (*domain.Collection, error) {
	return nil, nil
}

func TestRefreshMovieCoordinatesWithConcurrentMove(t *testing.T) {
	ctx, cancelTest := context.WithCancel(context.Background())
	defer cancelTest()

	tmp := t.TempDir()
	rootA := filepath.Join(tmp, "movies-a")
	rootB := filepath.Join(tmp, "movies-b")
	rootC := filepath.Join(tmp, "movies-c")
	oldDir := filepath.Join(rootA, "Refresh Race (2024)")
	for _, d := range []string{oldDir, rootB, rootC} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	relFile := "Refresh.Race.2024.mkv"
	oldFile := filepath.Join(oldDir, relFile)
	if err := os.WriteFile(oldFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339Nano)
	for _, rf := range []string{rootA, rootB, rootC} {
		if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
			Path:       rf,
			Accessible: 1,
			CreatedAt:  nowStr,
			UpdatedAt:  nowStr,
		}); err != nil {
			t.Fatalf("CreateRootFolder(%q): %v", rf, err)
		}
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              991009,
		ImdbID:              "tt991009",
		Title:               "Refresh Race",
		OriginalTitle:       "Refresh Race",
		SortTitle:           "refresh race",
		CleanTitle:          "refreshrace",
		Year:                2024,
		Overview:            "old overview",
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                oldDir,
		RootFolderPath:      rootA,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}
	mfRow, err := st.WriteQueries().CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       movieRow.ID,
		RelativePath:  relFile,
		Path:          oldFile,
		Size:          5,
		DateAdded:     nowStr,
		QualityJson:   `{}`,
		LanguagesJson: `[]`,
	})
	if err != nil {
		t.Fatalf("CreateMovieFile: %v", err)
	}

	// Interleaving 1: RefreshMovie starts before a move, pauses in provider lookup while the move
	// commits to rootB, then resumes and writes refreshed metadata. The move's path must survive.
	lookupEntered := make(chan struct{})
	lookupRelease := make(chan struct{})
	lookup2Done := make(chan struct{})
	var lookupCount atomic.Int32
	provider := &blockingRefreshProvider{
		onLookup: func(lookupCtx context.Context, tmdbID int) (*domain.Movie, error) {
			n := lookupCount.Add(1)
			title := "Refresh Race Updated"
			switch n {
			case 1:
				close(lookupEntered)
				select {
				case <-lookupRelease:
				case <-lookupCtx.Done():
					return nil, lookupCtx.Err()
				}
			case 2:
				title = "Refresh Race Updated 2"
				defer close(lookup2Done)
			}
			return &domain.Movie{
				TMDBID:           tmdbID,
				IMDbID:           "tt991009",
				Title:            title,
				OriginalTitle:    title,
				Year:             2024,
				Overview:         "fresh overview",
				OriginalLanguage: domain.Language{ID: 1, Name: "English"},
				DigitalRelease:   ptrTime(now.Add(-24 * time.Hour)),
			}, nil
		},
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Provider:  provider,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	type refreshRes struct {
		movie *domain.Movie
		err   error
	}
	refreshCh := make(chan refreshRes, 1)
	go func() {
		m, rerr := svc.RefreshMovie(ctx, movieRow.ID)
		refreshCh <- refreshRes{movie: m, err: rerr}
	}()

	select {
	case <-lookupEntered:
	case <-time.After(3 * time.Second):
		cancelTest()
		t.Fatal("timed out waiting for RefreshMovie to enter provider lookup")
	}

	// Commit a move from rootA to rootB while RefreshMovie is mid-lookup. Run asynchronously
	// with a bounded timeout so a regression holding the lock across lookup fails promptly.
	dirB := filepath.Join(rootB, "Refresh Race (2024)")
	cur, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		cancelTest()
		t.Fatalf("GetMovie before move: %v", err)
	}
	moveB := *cur
	moveB.RootFolderPath = rootB
	moveB.Path = dirB
	moveBErrCh := make(chan error, 1)
	go func() {
		_, merr := svc.UpdateMovieWithMove(ctx, moveB, library.MovieMoveHooks{
			ExpectedOldPath: &oldDir,
			MoveDir: func(newPath string) (bool, error) {
				if err := os.Rename(oldDir, newPath); err != nil {
					return false, err
				}
				return true, nil
			},
		})
		moveBErrCh <- merr
	}()

	select {
	case merr := <-moveBErrCh:
		if merr != nil {
			cancelTest()
			t.Fatalf("UpdateMovieWithMove to rootB: %v", merr)
		}
	case <-time.After(3 * time.Second):
		cancelTest()
		t.Fatal("timed out waiting for first move to rootB while RefreshMovie was blocked in provider lookup")
	}

	// Allow RefreshMovie to finish writing.
	close(lookupRelease)
	res1 := <-refreshCh
	if res1.err != nil {
		t.Fatalf("RefreshMovie interleaving 1: %v", res1.err)
	}
	if res1.movie == nil || res1.movie.Path != dirB || res1.movie.RootFolderPath != rootB {
		t.Fatalf("RefreshMovie interleaving 1 returned stale path: %+v, want %q / %q", res1.movie, dirB, rootB)
	}

	after1, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie after interleaving 1: %v", err)
	}
	if after1.Path != dirB || after1.RootFolderPath != rootB {
		t.Fatalf("RefreshMovie clobbered moved path: path=%q root=%q, want %q / %q", after1.Path, after1.RootFolderPath, dirB, rootB)
	}
	if after1.Title != "Refresh Race Updated" || after1.Overview != "fresh overview" {
		t.Fatalf("RefreshMovie metadata not persisted: title=%q overview=%q", after1.Title, after1.Overview)
	}
	gotMF1, err := st.ReadQueries().GetMovieFile(ctx, mfRow.ID)
	if err != nil {
		t.Fatalf("GetMovieFile: %v", err)
	}
	if gotMF1.Path != filepath.Join(dirB, relFile) {
		t.Fatalf("movie_file path = %q, want %q", gotMF1.Path, filepath.Join(dirB, relFile))
	}

	// Interleaving 2: Move holds per-movie lock inside MoveDir while RefreshMovie finishes lookup
	// and waits on lockMovie(id); RefreshMovie must observe and preserve dirC after the move commits.
	moveEntered := make(chan struct{})
	moveRelease := make(chan struct{})
	dirC := filepath.Join(rootC, "Refresh Race (2024)")
	moveErrCh := make(chan error, 1)
	go func() {
		moveC := *after1
		moveC.RootFolderPath = rootC
		moveC.Path = dirC
		_, merr := svc.UpdateMovieWithMove(ctx, moveC, library.MovieMoveHooks{
			ExpectedOldPath: &dirB,
			MoveDir: func(newPath string) (bool, error) {
				close(moveEntered)
				select {
				case <-moveRelease:
				case <-ctx.Done():
					return false, ctx.Err()
				}
				if err := os.Rename(dirB, newPath); err != nil {
					return false, err
				}
				return true, nil
			},
		})
		moveErrCh <- merr
	}()

	select {
	case <-moveEntered:
	case <-time.After(3 * time.Second):
		cancelTest()
		t.Fatal("timed out waiting for move to rootC to acquire per-movie lock")
	}

	refresh2Ch := make(chan refreshRes, 1)
	go func() {
		m, rerr := svc.RefreshMovie(ctx, movieRow.ID)
		refresh2Ch <- refreshRes{movie: m, err: rerr}
	}()

	// Wait for the second metadata lookup while MoveDir still holds the lock.
	select {
	case <-lookup2Done:
	case r := <-refresh2Ch:
		close(moveRelease)
		t.Fatalf("RefreshMovie finished before locked move released: res=%+v", r)
	case <-time.After(3 * time.Second):
		close(moveRelease)
		cancelTest()
		t.Fatal("timed out waiting for second RefreshMovie provider lookup")
	}

	select {
	case res := <-refresh2Ch:
		close(moveRelease)
		t.Fatalf("RefreshMovie finished before the move released its lock: %+v", res)
	case <-time.After(40 * time.Millisecond):
	}

	close(moveRelease)
	if merr := <-moveErrCh; merr != nil {
		t.Fatalf("UpdateMovieWithMove to rootC: %v", merr)
	}
	res2 := <-refresh2Ch
	if res2.err != nil {
		t.Fatalf("RefreshMovie interleaving 2: %v", res2.err)
	}
	if res2.movie == nil || res2.movie.Path != dirC || res2.movie.RootFolderPath != rootC {
		t.Fatalf("RefreshMovie interleaving 2 returned stale path: %+v, want %q / %q", res2.movie, dirC, rootC)
	}

	after2, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie after interleaving 2: %v", err)
	}
	if after2.Path != dirC || after2.RootFolderPath != rootC {
		t.Fatalf("RefreshMovie after locked move clobbered path: path=%q root=%q, want %q / %q", after2.Path, after2.RootFolderPath, dirC, rootC)
	}
	if after2.Title != "Refresh Race Updated 2" {
		t.Fatalf("second RefreshMovie metadata not persisted: title=%q", after2.Title)
	}
}

func TestMovieMutationsCancelWhileWaitingForMoveLock(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootA := filepath.Join(tmp, "movies-a")
	rootB := filepath.Join(tmp, "movies-b")
	oldDir := filepath.Join(rootA, "Lock Cancel (2024)")
	for _, d := range []string{oldDir, rootB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339Nano)
	for _, rf := range []string{rootA, rootB} {
		if _, err := st.WriteQueries().CreateRootFolder(ctx, sqlc.CreateRootFolderParams{
			Path:       rf,
			Accessible: 1,
			CreatedAt:  nowStr,
			UpdatedAt:  nowStr,
		}); err != nil {
			t.Fatalf("CreateRootFolder(%q): %v", rf, err)
		}
	}
	qp, err := st.WriteQueries().CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:           "HD-1080p",
		UpgradeAllowed: 1,
		Cutoff:         7,
		ItemsJson:      "[]",
		LanguageID:     1,
	})
	if err != nil {
		t.Fatalf("CreateQualityProfile: %v", err)
	}

	movieRow, err := st.WriteQueries().CreateMovie(ctx, sqlc.CreateMovieParams{
		TmdbID:              991010,
		ImdbID:              "tt991010",
		Title:               "Lock Cancel",
		OriginalTitle:       "Lock Cancel",
		SortTitle:           "lock cancel",
		CleanTitle:          "lockcancel",
		Year:                2024,
		Overview:            "initial overview",
		Status:              string(domain.MovieStatusReleased),
		MinimumAvailability: string(domain.MovieStatusReleased),
		Monitored:           1,
		Path:                oldDir,
		RootFolderPath:      rootA,
		QualityProfileID:    qp.ID,
		OriginalLanguageID:  1,
		GenresJson:          "[]",
		RatingsJson:         "{}",
		ImagesJson:          "[]",
		AddedAt:             nowStr,
	})
	if err != nil {
		t.Fatalf("CreateMovie: %v", err)
	}

	provider := &blockingRefreshProvider{
		onLookup: func(_ context.Context, tmdbID int) (*domain.Movie, error) {
			return &domain.Movie{
				TMDBID:           tmdbID,
				IMDbID:           "tt991010",
				Title:            "Lock Cancel Refreshed",
				OriginalTitle:    "Lock Cancel Refreshed",
				Year:             2024,
				Overview:         "refreshed overview",
				OriginalLanguage: domain.Language{ID: 1, Name: "English"},
				DigitalRelease:   ptrTime(now.Add(-24 * time.Hour)),
			}, nil
		},
	}

	svc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Provider:  provider,
		Organizer: organizer.NewBuilder(organizer.DefaultNamingConfig()),
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	moveEntered := make(chan struct{})
	moveRelease := make(chan struct{})
	var releaseMoveOnce sync.Once
	releaseMove := func() {
		releaseMoveOnce.Do(func() { close(moveRelease) })
	}
	moveErrCh := make(chan error, 1)
	var bgWG sync.WaitGroup
	t.Cleanup(func() {
		releaseMove()
		bgWG.Wait()
	})

	dirB := filepath.Join(rootB, "Lock Cancel (2024)")
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		cur, gerr := svc.GetMovie(ctx, movieRow.ID)
		if gerr != nil {
			moveErrCh <- gerr
			return
		}
		moved := *cur
		moved.RootFolderPath = rootB
		moved.Path = dirB
		_, merr := svc.UpdateMovieWithMove(ctx, moved, library.MovieMoveHooks{
			ExpectedOldPath: &oldDir,
			MoveDir: func(newPath string) (bool, error) {
				close(moveEntered)
				<-moveRelease
				if err := os.Rename(oldDir, newPath); err != nil {
					return false, err
				}
				return true, nil
			},
		})
		moveErrCh <- merr
	}()

	select {
	case <-moveEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for move to acquire lock")
	}

	runCanceledMutation := func(label string, fn func() error) {
		t.Helper()
		errCh := make(chan error, 1)
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			errCh <- fn()
		}()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s err = %v, want context.DeadlineExceeded", label, err)
			}
		case <-time.After(3 * time.Second):
			releaseMove()
			t.Fatalf("%s did not honor context cancellation within 3s while waiting for move lock", label)
		}
	}

	// While move holds the per-movie lock, canceled Update, Refresh, and Delete must all
	// stop waiting promptly and return context.DeadlineExceeded without mutating the movie.
	cur, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie: %v", err)
	}
	edit := *cur
	edit.Monitored = false
	runCanceledMutation("UpdateMovieWithMove", func() error {
		updateCtx, cancelUpdate := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancelUpdate()
		_, err := svc.UpdateMovieWithMove(updateCtx, edit, library.MovieMoveHooks{})
		return err
	})
	runCanceledMutation("RefreshMovie", func() error {
		refreshCtx, cancelRefresh := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancelRefresh()
		_, err := svc.RefreshMovie(refreshCtx, movieRow.ID)
		return err
	})
	runCanceledMutation("DeleteMovie", func() error {
		deleteCtx, cancelDelete := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancelDelete()
		return svc.DeleteMovie(deleteCtx, movieRow.ID, library.DeleteOptions{})
	})
	imp := importer.New(st, mediainfo.NewFFProbe(), nil, importer.DefaultConfig())
	runCanceledMutation("default importer RescanMovie", func() error {
		rescanCtx, cancelRescan := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancelRescan()
		_, err := imp.RescanMovie(rescanCtx, movieRow.ID)
		return err
	})

	// Release the move and verify it commits cleanly and subsequent mutations still acquire the lock.
	releaseMove()
	select {
	case merr := <-moveErrCh:
		if merr != nil {
			t.Fatalf("UpdateMovieWithMove: %v", merr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for move to complete after release")
	}
	after, err := svc.GetMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("GetMovie after move: %v", err)
	}
	if after.Path != dirB || !after.Monitored {
		t.Fatalf("unexpected state after move and canceled waiters: path=%q monitored=%v", after.Path, after.Monitored)
	}
	refreshed, err := svc.RefreshMovie(ctx, movieRow.ID)
	if err != nil {
		t.Fatalf("RefreshMovie after move released: %v", err)
	}
	if refreshed.Path != dirB || refreshed.Title != "Lock Cancel Refreshed" {
		t.Fatalf("unexpected refreshed movie after move: %+v", refreshed)
	}
}

func TestLibraryMutationWaitsForAJournalGroupOfTheSameMovie(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, svc, _, rootDir, profileID, _, _ := setupLibraryFixture(t)
	added, err := svc.AddMovie(ctx, library.AddMovieRequest{
		TMDBID: 603, QualityProfileID: profileID, RootFolderPath: rootDir,
		MinimumAvailability: domain.MovieStatusReleased, Monitored: true,
	})
	if err != nil {
		t.Fatalf("AddMovie: %v", err)
	}
	lock, err := fsjournal.LockMedia(ctx, st, fsjournal.Movie(added.ID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	g, err := fsjournal.New(st, fsjournal.OS{}).Begin(ctx, lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = g.Close(context.Background()) }()

	done := make(chan error, 1)
	go func() { done <- svc.DeleteMovie(ctx, added.ID, library.DeleteOptions{}) }()
	if err := fsjournal.WaitForContention(ctx, st, fsjournal.Movie(added.ID)); err != nil {
		t.Fatalf("DeleteMovie did not wait on the journal's lock: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("DeleteMovie ran while a journal group held the movie: %v", err)
	default:
	}
	if _, err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
	lock.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("DeleteMovie after release: %v", err)
	}
	if _, err := st.ReadQueries().GetMovie(ctx, added.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("movie still there after DeleteMovie: %v", err)
	}
}
