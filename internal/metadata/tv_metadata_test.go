package metadata_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/metadata"
)

const skyhookBreakingBadSearchFixture = `[
  {
    "tvdbId": 81189,
    "title": "Breaking Bad",
    "overview": "When Walter White, a chemistry teacher, is diagnosed with Stage III cancer, he turns to manufacturing methamphetamine.",
    "slug": "breaking-bad",
    "originalCountry": "usa",
    "originalLanguage": "eng",
    "language": "eng",
    "firstAired": "2008-01-20",
    "lastAired": "2013-09-29",
    "tvMazeId": 169,
    "tmdbId": 1396,
    "imdbId": "tt0903747",
    "status": "Ended",
    "runtime": 48,
    "timeOfDay": {"hours": 21, "minutes": 0},
    "originalNetwork": "AMC",
    "network": "AMC",
    "genres": ["Crime", "Drama", "Thriller", "Western"],
    "contentRating": "TV-MA",
    "rating": {"count": 2713171, "value": "9.5"},
    "alternativeTitles": [
      {"title": "Breaking Bad: Original Minisodes"}
    ],
    "images": [
      {"coverType": "Banner", "url": "https://artworks.thetvdb.com/banners/graphical/81189-g21.jpg"},
      {"coverType": "Poster", "url": "https://artworks.thetvdb.com/banners/posters/81189-10.jpg"},
      {"coverType": "Fanart", "url": "https://artworks.thetvdb.com/banners/fanart/original/81189-21.jpg"},
      {"coverType": "Clearlogo", "url": "https://artworks.thetvdb.com/banners/v4/series/81189/clearlogo/611b4df33bac5.png"}
    ]
  }
]`

const skyhookBreakingBadShowFixture = `{
  "tvdbId": 81189,
  "title": "Breaking Bad",
  "overview": "When Walter White, a chemistry teacher, is diagnosed with Stage III cancer and given a prognosis of two years left to live, he chooses to enter a dangerous world of drugs and crime.",
  "slug": "breaking-bad",
  "originalCountry": "usa",
  "originalLanguage": "eng",
  "language": "eng",
  "firstAired": "2008-01-20",
  "lastAired": "2013-09-29",
  "tvRageId": 18164,
  "tvMazeId": 169,
  "tmdbId": 1396,
  "imdbId": "tt0903747",
  "malIds": [],
  "anidbIds": [],
  "aniListIds": [],
  "status": "Ended",
  "runtime": 48,
  "timeOfDay": {"hours": 21, "minutes": 0},
  "originalNetwork": "AMC",
  "network": "AMC",
  "genres": ["Crime", "Drama", "Thriller", "Western"],
  "contentRating": "TV-MA",
  "rating": {"count": 2713171, "value": "9.5"},
  "alternativeTitles": [
    {"title": "Breaking Bad: Original Minisodes"},
    {"title": "BrBa"}
  ],
  "images": [
    {"coverType": "Banner", "url": "https://artworks.thetvdb.com/banners/graphical/81189-g21.jpg"},
    {"coverType": "Poster", "url": "https://artworks.thetvdb.com/banners/posters/81189-10.jpg"},
    {"coverType": "Fanart", "url": "https://artworks.thetvdb.com/banners/fanart/original/81189-21.jpg"},
    {"coverType": "Clearlogo", "url": "https://artworks.thetvdb.com/banners/v4/series/81189/clearlogo/611b4df33bac5.png"}
  ],
  "seasons": [
    {"seasonNumber": 0},
    {"seasonNumber": 1},
    {"seasonNumber": 5}
  ],
  "episodes": [
    {
      "tvdbShowId": 81189,
      "tvdbId": 3859781,
      "seasonNumber": 0,
      "episodeNumber": 1,
      "title": "Good Cop / Bad Cop",
      "airDate": "2009-02-17",
      "airDateUtc": "2009-02-18T02:00:00Z",
      "runtime": 3,
      "overview": "Hank and Marie try to spice up their relationship on Valentine's Day."
    },
    {
      "tvdbShowId": 81189,
      "tvdbId": 349232,
      "seasonNumber": 1,
      "episodeNumber": 1,
      "absoluteEpisodeNumber": 1,
      "title": "Pilot",
      "airDate": "2008-01-20",
      "airDateUtc": "2008-01-21T02:00:00Z",
      "runtime": 58,
      "overview": "Walter White turns 50 and begins cooking meth."
    },
    {
      "tvdbShowId": 81189,
      "tvdbId": 4553042,
      "seasonNumber": 5,
      "episodeNumber": 16,
      "absoluteEpisodeNumber": 62,
      "title": "Felina",
      "airDate": "2013-09-29",
      "airDateUtc": "2013-09-30T01:00:00Z",
      "runtime": 55,
      "finaleType": "series",
      "overview": "All bad things must come to an end."
    }
  ]
}`

const skyhookAnimeShowFixture = `{
  "tvdbId": 267440,
  "title": "Attack on Titan",
  "slug": "attack-on-titan",
  "originalLanguage": "jpn",
  "firstAired": "2013-04-07",
  "tmdbId": 1429,
  "imdbId": "tt2560140",
  "malIds": [16498],
  "status": "Continuing",
  "runtime": 25,
  "timeOfDay": {"hours": 1, "minutes": 58},
  "network": "MBS",
  "genres": ["Action", "Animation", "Anime"],
  "contentRating": "TV-MA",
  "rating": {"count": 510000, "value": 9.1},
  "alternativeTitles": [
    {"title": "Shingeki no Kyojin", "seasonNumber": -1, "sceneSeasonNumber": -1},
    {"title": "Attack on Titan: The Final Season", "seasonNumber": 4, "sceneSeasonNumber": 4}
  ],
  "images": [
    {"coverType": "Poster", "url": "https://artworks.thetvdb.com/banners/posters/267440-1.jpg"}
  ],
  "seasons": [
    {"seasonNumber": 1},
    {"seasonNumber": 4}
  ],
  "episodes": [
    {
      "tvdbShowId": 267440,
      "tvdbId": 4516067,
      "seasonNumber": 1,
      "episodeNumber": 1,
      "absoluteEpisodeNumber": 1,
      "title": "To You, in 2,000 Years: The Fall of Shiganshina (1)",
      "airDate": "2013-04-07",
      "airDateUtc": "2013-04-06T15:30:00Z",
      "runtime": 26,
      "overview": "Humanity lives inside concentric walls."
    },
    {
      "tvdbShowId": 267440,
      "tvdbId": 7982101,
      "seasonNumber": 4,
      "episodeNumber": 1,
      "absoluteEpisodeNumber": 60,
      "title": "The Other Side of the Sea",
      "airDate": "2020-12-07",
      "airDateUtc": "2020-12-06T15:10:00Z",
      "runtime": 24,
      "overview": "Across the sea in Marley."
    }
  ]
}`

const skyhookUpcomingShowFixture = `{
  "tvdbId": 99999,
  "title": "Upcoming Sci-Fi",
  "slug": "upcoming-sci-fi",
  "originalLanguage": "eng",
  "firstAired": "2027-03-15",
  "status": "Upcoming",
  "runtime": 50,
  "network": "HBO",
  "seasons": [{"seasonNumber": 1}],
  "episodes": []
}`

func TestSkyHookSearchLookupTVDBIMDBAndAnime(t *testing.T) {
	var seenUserAgent atomic.Value
	var seenSearchTerms []string
	var showAttempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUserAgent.Store(r.Header.Get("User-Agent"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search/en/":
			term := r.URL.Query().Get("term")
			seenSearchTerms = append(seenSearchTerms, term)
			switch term {
			case "breaking bad", "tvdb:81189", "imdb:tt0903747":
				_, _ = w.Write([]byte(skyhookBreakingBadSearchFixture))
			default:
				_, _ = w.Write([]byte(`[]`))
			}
		case "/shows/en/81189":
			if showAttempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("ETag", `"skyhook-81189"`)
			_, _ = w.Write([]byte(skyhookBreakingBadShowFixture))
		case "/shows/en/267440":
			_, _ = w.Write([]byte(skyhookAnimeShowFixture))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := metadata.NewSkyHookClient(metadata.SkyHookConfig{
		BaseURL:     srv.URL,
		RateLimiter: metadata.NewRateLimiter(100, 10),
	})

	ctx := context.Background()

	// Search plain, tvdb:<id>, and imdb:<id>
	res, err := client.SearchSeries(ctx, "breaking bad")
	if err != nil {
		t.Fatalf("SearchSeries plain: %v", err)
	}
	if len(res) != 1 || res[0].TVDBID != 81189 || res[0].Title != "Breaking Bad" {
		t.Fatalf("unexpected search result: %+v", res)
	}
	if got, _ := seenUserAgent.Load().(string); got != "Telecine/1.0" {
		t.Fatalf("expected User-Agent Telecine/1.0, got %q", got)
	}

	if resTVDB, err := client.SearchSeries(ctx, "tvdb: 81189"); err != nil || len(resTVDB) != 1 || resTVDB[0].TVDBID != 81189 {
		t.Fatalf("SearchSeries tvdb prefix failed: res=%+v err=%v", resTVDB, err)
	}
	if resIMDB, err := client.SearchSeries(ctx, "imdb:903747"); err != nil || len(resIMDB) != 1 || resIMDB[0].TVDBID != 81189 {
		t.Fatalf("SearchSeries imdb prefix failed: res=%+v err=%v", resIMDB, err)
	}
	if len(seenSearchTerms) != 3 || seenSearchTerms[1] != "tvdb:81189" || seenSearchTerms[2] != "imdb:tt0903747" {
		t.Fatalf("unexpected normalized search terms: %+v", seenSearchTerms)
	}

	// LookupTVDB (also exercises 429 Retry-After backoff)
	details, err := client.LookupTVDB(ctx, 81189)
	if err != nil {
		t.Fatalf("LookupTVDB: %v", err)
	}
	if showAttempts.Load() != 2 {
		t.Fatalf("expected 2 attempts for 429 retry, got %d", showAttempts.Load())
	}

	s := details.Series
	if s.TVDBID != 81189 || s.TMDBID != 1396 || s.IMDbID != "tt0903747" || s.TVMazeID != 169 {
		t.Fatalf("unexpected IDs: %+v", s)
	}
	if s.TitleSlug != "breaking-bad" || s.SortTitle != "breaking bad" || s.CleanTitle != "breakingbad" {
		t.Fatalf("unexpected title variants: slug=%q sort=%q clean=%q", s.TitleSlug, s.SortTitle, s.CleanTitle)
	}
	if s.Year != 2008 || s.Runtime != 48 || s.Network != "AMC" || s.AirTime != "21:00" || s.Certification != "TV-MA" {
		t.Fatalf("unexpected metadata fields: year=%d runtime=%d net=%q air=%q cert=%q", s.Year, s.Runtime, s.Network, s.AirTime, s.Certification)
	}
	if s.Status != domain.SeriesStatusEnded || s.SeriesType != domain.SeriesTypeStandard || s.OriginalLanguage != domain.LanguageEnglish {
		t.Fatalf("unexpected status/type/lang: status=%s type=%s lang=%+v", s.Status, s.SeriesType, s.OriginalLanguage)
	}
	if s.FirstAired == nil || s.FirstAired.Format("2006-01-02") != "2008-01-20" {
		t.Fatalf("unexpected FirstAired: %v", s.FirstAired)
	}
	if len(s.Genres) != 4 || s.Genres[0] != "Crime" {
		t.Fatalf("unexpected genres: %+v", s.Genres)
	}
	if s.Ratings.IMDb == nil || s.Ratings.IMDb.Value != 9.5 || s.Ratings.IMDb.Votes != 2713171 {
		t.Fatalf("unexpected rating: %+v", s.Ratings.IMDb)
	}
	if len(s.Images) != 4 {
		t.Fatalf("expected 4 images, got %d", len(s.Images))
	}
	if s.Images[0].CoverType != domain.ImageTypeBanner || s.Images[1].CoverType != domain.ImageTypePoster || s.Images[2].CoverType != domain.ImageTypeFanart || s.Images[3].CoverType != domain.ImageTypeClearlogo {
		t.Fatalf("expected lowercase coverType values, got %+v", s.Images)
	}
	for _, img := range s.Images {
		if img.URL == "" || img.RemoteURL == "" || img.URL != img.RemoteURL {
			t.Fatalf("expected both url and remoteUrl populated, got %+v", img)
		}
	}
	if len(s.Seasons) != 3 || len(s.AlternateTitles) != 2 {
		t.Fatalf("unexpected seasons/altTitles: seasons=%d alts=%d", len(s.Seasons), len(s.AlternateTitles))
	}
	if len(details.Episodes) != 3 {
		t.Fatalf("expected 3 episodes, got %d", len(details.Episodes))
	}
	finale := details.Episodes[2]
	if finale.SeasonNumber != 5 || finale.EpisodeNumber != 16 || finale.FinaleType != "series" || finale.AirDate != "2013-09-29" || finale.AirDateUTC == nil {
		t.Fatalf("unexpected finale episode: %+v", finale)
	}
	if finale.AbsoluteEpisodeNumber == nil || *finale.AbsoluteEpisodeNumber != 62 {
		t.Fatalf("expected absoluteEpisodeNumber 62, got %v", finale.AbsoluteEpisodeNumber)
	}

	// LookupIMDBSeries resolves via search then LookupTVDB
	byIMDB, err := client.LookupIMDBSeries(ctx, "903747")
	if err != nil {
		t.Fatalf("LookupIMDBSeries: %v", err)
	}
	if byIMDB.Series.TVDBID != 81189 || len(byIMDB.Episodes) != 3 {
		t.Fatalf("unexpected LookupIMDBSeries result: %+v", byIMDB)
	}

	// Anime show with absolute episode numbers & season alt titles
	anime, err := client.LookupTVDB(ctx, 267440)
	if err != nil {
		t.Fatalf("LookupTVDB anime: %v", err)
	}
	if anime.Series.SeriesType != domain.SeriesTypeAnime || anime.Series.OriginalLanguage != domain.LanguageJapanese {
		t.Fatalf("expected anime Japanese series, got type=%s lang=%+v", anime.Series.SeriesType, anime.Series.OriginalLanguage)
	}
	if anime.Series.Status != domain.SeriesStatusContinuing || anime.Series.AirTime != "01:58" {
		t.Fatalf("unexpected anime status/airTime: %s / %s", anime.Series.Status, anime.Series.AirTime)
	}
	if len(anime.Series.AlternateTitles) != 2 || anime.Series.AlternateTitles[1].SeasonNumber == nil || *anime.Series.AlternateTitles[1].SeasonNumber != 4 {
		t.Fatalf("unexpected anime alt titles: %+v", anime.Series.AlternateTitles)
	}
	if len(anime.Episodes) != 2 || anime.Episodes[1].AbsoluteEpisodeNumber == nil || *anime.Episodes[1].AbsoluteEpisodeNumber != 60 {
		t.Fatalf("unexpected anime absolute episode number: %+v", anime.Episodes)
	}
}

func TestTMDBTVSearchFindSeasonsAndSecretRedaction(t *testing.T) {
	var seenSearchYear atomic.Value
	var seenAppend atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") != "tmdb-tv-secret-key" && r.Header.Get("Authorization") != "Bearer tmdb-tv-bearer" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search/tv":
			seenSearchYear.Store(r.URL.Query().Get("first_air_date_year"))
			_, _ = w.Write([]byte(`{
				"results": [{
					"id": 1396,
					"name": "Breaking Bad",
					"original_name": "Breaking Bad",
					"original_language": "en",
					"overview": "Chemistry teacher turns to crime.",
					"first_air_date": "2008-01-20",
					"poster_path": "/ztkUQFLlC19CCMYHW9o1zWhJRNq.jpg",
					"backdrop_path": "/tsRy63Mu5cu8etL1X7ZLyf7UP1M.jpg",
					"vote_average": 8.9,
					"vote_count": 14500
				}]
			}`))
		case "/find/81189":
			if r.URL.Query().Get("external_source") != "tvdb_id" {
				http.Error(w, "bad external_source", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"tv_results":[{"id":1396,"name":"Breaking Bad","first_air_date":"2008-01-20"}]}`))
		case "/find/tt0903747":
			if r.URL.Query().Get("external_source") != "imdb_id" {
				http.Error(w, "bad external_source", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"tv_results":[{"id":1396,"name":"Breaking Bad","first_air_date":"2008-01-20"}]}`))
		case "/tv/1396":
			seenAppend.Store(r.URL.Query().Get("append_to_response"))
			_, _ = w.Write([]byte(`{
				"id": 1396,
				"name": "Breaking Bad",
				"original_name": "Breaking Bad",
				"original_language": "en",
				"overview": "Walter White's descent.",
				"first_air_date": "2008-01-20",
				"status": "Ended",
				"episode_run_time": [45, 47],
				"poster_path": "/ztk.jpg",
				"backdrop_path": "/tsR.jpg",
				"vote_average": 8.9,
				"vote_count": 14500,
				"genres": [{"id": 18, "name": "Drama"}, {"id": 80, "name": "Crime"}],
				"networks": [{"id": 174, "name": "AMC"}],
				"seasons": [{"season_number": 0}, {"season_number": 1}, {"season_number": 5}],
				"external_ids": {"imdb_id": "tt0903747", "tvdb_id": 81189},
				"content_ratings": {"results": [{"iso_3166_1": "US", "rating": "TV-MA"}]},
				"alternative_titles": {"results": [{"iso_3166_1": "DE", "title": "Breaking Bad - Die Serie"}]},
				"images": {"posters": [{"file_path": "/ztk.jpg"}], "backdrops": [{"file_path": "/tsR.jpg"}]}
			}`))
		case "/tv/1396/season/0":
			http.NotFound(w, r)
		case "/tv/1396/season/1":
			_, _ = w.Write([]byte(`{
				"season_number": 1,
				"episodes": [
					{"id": 62085, "name": "Pilot", "overview": "First episode", "air_date": "2008-01-20", "season_number": 1, "episode_number": 1, "runtime": 58}
				]
			}`))
		case "/tv/1396/season/5":
			_, _ = w.Write([]byte(`{
				"season_number": 5,
				"episodes": [
					{"id": 62161, "name": "Felina", "overview": "Series finale", "air_date": "2013-09-29", "season_number": 5, "episode_number": 16, "runtime": 55}
				]
			}`))
		case "/find/999999":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom with tmdb-tv-secret-key and Bearer extra-secret-token"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := metadata.NewTMDBTVClient(metadata.TMDBConfig{
		BaseURL:     srv.URL,
		APIKey:      "tmdb-tv-secret-key",
		Country:     "FR", // exercises US content rating fallback
		RateLimiter: metadata.NewRateLimiter(100, 10),
		Redactor:    config.NewRedactor("extra-secret-token"),
	})

	ctx := context.Background()

	// Search with trailing year
	results, err := client.SearchSeries(ctx, "Breaking Bad (2008)")
	if err != nil {
		t.Fatalf("SearchSeries: %v", err)
	}
	if len(results) != 1 || results[0].TMDBID != 1396 || results[0].Year != 2008 {
		t.Fatalf("unexpected TMDB TV search results: %+v", results)
	}
	if got, _ := seenSearchYear.Load().(string); got != "2008" {
		t.Fatalf("expected first_air_date_year=2008, got %q", got)
	}

	// LookupTVDB via /find -> /tv/1396 -> /season/N
	details, err := client.LookupTVDB(ctx, 81189)
	if err != nil {
		t.Fatalf("LookupTVDB: %v", err)
	}
	if got, _ := seenAppend.Load().(string); got != "external_ids,content_ratings,alternative_titles,images" {
		t.Fatalf("unexpected append_to_response: %q", got)
	}
	if details.Series.TVDBID != 81189 || details.Series.TMDBID != 1396 || details.Series.IMDbID != "tt0903747" {
		t.Fatalf("unexpected IDs: %+v", details.Series)
	}
	if details.Series.Certification != "TV-MA" || details.Series.Network != "AMC" || details.Series.Runtime != 45 {
		t.Fatalf("unexpected metadata: cert=%q net=%q runtime=%d", details.Series.Certification, details.Series.Network, details.Series.Runtime)
	}
	if details.Series.Status != domain.SeriesStatusEnded || len(details.Series.AlternateTitles) != 1 {
		t.Fatalf("unexpected status/altTitles: %s / %+v", details.Series.Status, details.Series.AlternateTitles)
	}
	if len(details.Episodes) != 2 || details.Episodes[0].Title != "Pilot" || details.Episodes[1].Title != "Felina" {
		t.Fatalf("unexpected episodes: %+v", details.Episodes)
	}

	// LookupIMDBSeries
	byIMDB, err := client.LookupIMDBSeries(ctx, "tt0903747")
	if err != nil {
		t.Fatalf("LookupIMDBSeries: %v", err)
	}
	if byIMDB.Series.TMDBID != 1396 || len(byIMDB.Episodes) != 2 {
		t.Fatalf("unexpected LookupIMDBSeries result: %+v", byIMDB)
	}

	// Secret redaction on HTTP 500
	_, err = client.LookupTVDB(ctx, 999999)
	if err == nil {
		t.Fatal("expected HTTP 500 error")
	}
	if containsAny(err.Error(), "tmdb-tv-secret-key", "extra-secret-token") {
		t.Fatalf("secret leaked in HTTP 500 error: %v", err)
	}

	// Secret redaction on transport error with Bearer token
	badClient := metadata.NewTMDBTVClient(metadata.TMDBConfig{
		BaseURL:         "http://127.0.0.1:1",
		APIKey:          "tmdb-tv-secret-key",
		ReadAccessToken: "tmdb-tv-bearer",
		RateLimiter:     metadata.NewRateLimiter(100, 10),
	})
	_, err = badClient.LookupTVDB(ctx, 81189)
	if err == nil {
		t.Fatal("expected transport error")
	}
	if containsAny(err.Error(), "tmdb-tv-secret-key", "tmdb-tv-bearer") {
		t.Fatalf("secret leaked in transport error: %v", err)
	}
}

func TestFallbackTVProvider(t *testing.T) {
	var skyhookStatus atomic.Int32
	skyhookStatus.Store(http.StatusServiceUnavailable)

	skyhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(skyhookStatus.Load()))
	}))
	defer skyhookSrv.Close()

	var tmdbCalls atomic.Int32
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tmdbCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search/tv":
			_, _ = w.Write([]byte(`{"results":[{"id":1396,"name":"Breaking Bad","first_air_date":"2008-01-20"}]}`))
		case "/find/81189", "/find/tt0903747":
			_, _ = w.Write([]byte(`{"tv_results":[{"id":1396,"name":"Breaking Bad","first_air_date":"2008-01-20"}]}`))
		case "/tv/1396":
			_, _ = w.Write([]byte(`{"id":1396,"name":"Breaking Bad","status":"Ended","seasons":[{"season_number":1}],"external_ids":{"imdb_id":"tt0903747","tvdb_id":81189}}`))
		case "/tv/1396/season/1":
			_, _ = w.Write([]byte(`{"season_number":1,"episodes":[{"id":1,"name":"Pilot","season_number":1,"episode_number":1}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	skyhook := metadata.NewSkyHookClient(metadata.SkyHookConfig{
		BaseURL:     skyhookSrv.URL,
		RateLimiter: metadata.NewRateLimiter(100, 10),
	})
	tmdb := metadata.NewTMDBTVClient(metadata.TMDBConfig{
		BaseURL:     tmdbSrv.URL,
		APIKey:      "k",
		RateLimiter: metadata.NewRateLimiter(100, 10),
	})
	provider := metadata.NewFallbackTVProvider(skyhook, tmdb)
	ctx := context.Background()

	// Fallback on 503, 500, and 404
	for _, code := range []int32{http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusNotFound} {
		skyhookStatus.Store(code)

		details, err := provider.LookupTVDB(ctx, 81189)
		if err != nil {
			t.Fatalf("LookupTVDB fallback on %d: %v", code, err)
		}
		if details.Series.TMDBID != 1396 || len(details.Episodes) != 1 {
			t.Fatalf("unexpected fallback details on %d: %+v", code, details)
		}

		byIMDB, err := provider.LookupIMDBSeries(ctx, "tt0903747")
		if err != nil || byIMDB.Series.TVDBID != 81189 {
			t.Fatalf("LookupIMDBSeries fallback on %d failed: %+v, err=%v", code, byIMDB, err)
		}

		searchRes, err := provider.SearchSeries(ctx, "Breaking Bad")
		if err != nil || len(searchRes) != 1 || searchRes[0].TMDBID != 1396 {
			t.Fatalf("SearchSeries fallback on %d failed: %+v, err=%v", code, searchRes, err)
		}
	}

	// Non-fallback on context.Canceled
	beforeCalls := tmdbCalls.Load()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := provider.LookupTVDB(canceledCtx, 81189); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := provider.LookupIMDBSeries(canceledCtx, "tt0903747"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from LookupIMDBSeries, got %v", err)
	}
	if _, err := provider.SearchSeries(canceledCtx, "Breaking Bad"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from SearchSeries, got %v", err)
	}
	if tmdbCalls.Load() != beforeCalls {
		t.Fatalf("expected 0 fallback calls on context.Canceled, got %d", tmdbCalls.Load()-beforeCalls)
	}
}

func TestCachedTVProviderAdaptiveTTLsETag304AndForceRefresh(t *testing.T) {
	st := openTestStore(t)

	var hits atomic.Int32
	var titleUpdated atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/shows/en/81189":
			if r.Header.Get("If-None-Match") == `"skyhook-81189-v1"` {
				w.Header().Set("ETag", `"skyhook-81189-v1"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"skyhook-81189-v1"`)
			if !titleUpdated.Load() {
				_, _ = w.Write([]byte(skyhookBreakingBadShowFixture))
			} else {
				_, _ = w.Write([]byte(`{
					"tvdbId": 81189,
					"title": "Breaking Bad (Remastered)",
					"slug": "breaking-bad",
					"status": "Ended",
					"seasons": [],
					"episodes": []
				}`))
			}
		case "/shows/en/267440":
			_, _ = w.Write([]byte(skyhookAnimeShowFixture))
		case "/shows/en/99999":
			_, _ = w.Write([]byte(skyhookUpcomingShowFixture))
		case "/search/en/":
			if r.URL.Query().Get("term") == "imdb:tt0903747" {
				_, _ = w.Write([]byte(skyhookBreakingBadSearchFixture))
				return
			}
			_, _ = w.Write([]byte(skyhookBreakingBadSearchFixture))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	skyhook := metadata.NewSkyHookClient(metadata.SkyHookConfig{
		BaseURL:     srv.URL,
		RateLimiter: metadata.NewRateLimiter(100, 10),
		Now:         clock,
	})
	cached := metadata.NewCachedTVProvider(skyhook, st, metadata.CacheConfig{
		ActiveTTL:  24 * time.Hour,
		ArchiveTTL: 14 * 24 * time.Hour,
		SearchTTL:  1 * time.Hour,
		Now:        clock,
	})

	ctx := context.Background()

	// 1. Ended series gets 14d ArchiveTTL under tvdb:series:81189
	d1, err := cached.LookupTVDB(ctx, 81189)
	if err != nil {
		t.Fatalf("first LookupTVDB: %v", err)
	}
	if d1.Series.Title != "Breaking Bad" || hits.Load() != 1 {
		t.Fatalf("unexpected first lookup: title=%q hits=%d", d1.Series.Title, hits.Load())
	}
	endedEntry, err := st.ReadQueries().GetMetadataCache(ctx, "tvdb:series:81189")
	if err != nil {
		t.Fatalf("GetMetadataCache ended: %v", err)
	}
	if endedEntry.ExpiresAt != now.Add(14*24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("expected 14d TTL for ended series, got %s", endedEntry.ExpiresAt)
	}

	// 2. Continuing and upcoming series get 24h ActiveTTL
	if _, err := cached.LookupTVDB(ctx, 267440); err != nil {
		t.Fatalf("LookupTVDB continuing: %v", err)
	}
	contEntry, err := st.ReadQueries().GetMetadataCache(ctx, "tvdb:series:267440")
	if err != nil || contEntry.ExpiresAt != now.Add(24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("expected 24h TTL for continuing series, entry=%+v err=%v", contEntry, err)
	}

	if _, err := cached.LookupTVDB(ctx, 99999); err != nil {
		t.Fatalf("LookupTVDB upcoming: %v", err)
	}
	upEntry, err := st.ReadQueries().GetMetadataCache(ctx, "tvdb:series:99999")
	if err != nil || upEntry.ExpiresAt != now.Add(24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("expected 24h TTL for upcoming series, entry=%+v err=%v", upEntry, err)
	}

	// 3. Cache hit makes 0 HTTP calls
	beforeHits := hits.Load()
	d2, err := cached.LookupTVDB(ctx, 81189)
	if err != nil || d2.Series.Title != "Breaking Bad" || hits.Load() != beforeHits {
		t.Fatalf("expected cache hit with 0 HTTP calls, hits=%d->%d err=%v", beforeHits, hits.Load(), err)
	}

	// 4. SearchSeries caches under tv:search:<normalized-query> for 1h
	sr1, err := cached.SearchSeries(ctx, "  Breaking   Bad ")
	if err != nil || len(sr1) != 1 {
		t.Fatalf("SearchSeries miss: res=%+v err=%v", sr1, err)
	}
	searchEntry, err := st.ReadQueries().GetMetadataCache(ctx, "tv:search:breaking bad")
	if err != nil || searchEntry.ExpiresAt != now.Add(1*time.Hour).Format(time.RFC3339) {
		t.Fatalf("expected 1h TTL under tv:search:breaking bad, entry=%+v err=%v", searchEntry, err)
	}
	searchHits := hits.Load()
	if sr2, err := cached.SearchSeries(ctx, "breaking bad"); err != nil || len(sr2) != 1 || hits.Load() != searchHits {
		t.Fatalf("expected SearchSeries cache hit with 0 HTTP calls, hits=%d->%d", searchHits, hits.Load())
	}

	// 5. LookupIMDBSeries caches under tv:imdb:<id>
	imdb1, err := cached.LookupIMDBSeries(ctx, "903747")
	if err != nil || imdb1.Series.TVDBID != 81189 {
		t.Fatalf("LookupIMDBSeries miss: %+v err=%v", imdb1, err)
	}
	if _, err := st.ReadQueries().GetMetadataCache(ctx, "tv:imdb:tt0903747"); err != nil {
		t.Fatalf("expected tv:imdb:tt0903747 cache entry: %v", err)
	}
	imdbHits := hits.Load()
	if _, err := cached.LookupIMDBSeries(ctx, "tt0903747"); err != nil || hits.Load() != imdbHits {
		t.Fatalf("expected LookupIMDBSeries cache hit with 0 HTTP calls, hits=%d->%d err=%v", imdbHits, hits.Load(), err)
	}

	// 6. Expiry -> ETag If-None-Match -> 304 Not Modified refreshes TTL
	now = now.Add(15 * 24 * time.Hour)
	before304 := hits.Load()
	d3, err := cached.LookupTVDB(ctx, 81189)
	if err != nil {
		t.Fatalf("ETag 304 LookupTVDB: %v", err)
	}
	if hits.Load() != before304+1 || d3.Series.Title != "Breaking Bad" || len(d3.Episodes) != 3 {
		t.Fatalf("expected 1 revalidation request returning cached details, hits=%d title=%q eps=%d", hits.Load(), d3.Series.Title, len(d3.Episodes))
	}
	refreshedEntry, err := st.ReadQueries().GetMetadataCache(ctx, "tvdb:series:81189")
	if err != nil || refreshedEntry.ExpiresAt != now.Add(14*24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("expected refreshed 14d TTL after 304, got %+v err=%v", refreshedEntry, err)
	}

	// 7. WithForceRefresh bypasses fresh cache and fetches updated data
	titleUpdated.Store(true)
	d4, err := cached.LookupTVDB(metadata.WithForceRefresh(ctx), 81189)
	if err != nil {
		t.Fatalf("WithForceRefresh LookupTVDB: %v", err)
	}
	if d4.Series.Title != "Breaking Bad (Remastered)" || hits.Load() != before304+2 {
		t.Fatalf("expected fresh fetch on WithForceRefresh, title=%q hits=%d", d4.Series.Title, hits.Load())
	}
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if n != "" && strings.Contains(s, n) {
			return true
		}
	}
	return false
}
