package main

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type mockMovieMeta struct {
	TMDBID        int
	IMDbID        string
	Title         string
	Year          int
	ReleaseDate   string
	DigitalDate   string
	Runtime       int
	Overview      string
	Genres        []string
	Studio        string
	Certification string
	VoteAverage   float64
	VoteCount     int
	Popularity    float64
	PosterSlug    string
	AccentColor   string
}

type mockEpisodeMeta struct {
	TVDBID        int
	SeasonNumber  int
	EpisodeNumber int
	Title         string
	AirDate       string
	Runtime       int
	Overview      string
}

type mockSeriesMeta struct {
	TVDBID        int
	TMDBID        int
	IMDbID        string
	Title         string
	Slug          string
	Year          int
	FirstAired    string
	Runtime       int
	Network       string
	Status        string
	Certification string
	Overview      string
	Genres        []string
	RatingValue   float64
	RatingCount   int
	PosterSlug    string
	AccentColor   string
	Seasons       []int
	Episodes      []mockEpisodeMeta
}

// MetadataServer serves local TMDB v3 (/tmdb/...) and SkyHook (/skyhook/...) JSON
// APIs plus local SVG posters (/posters/<slug>.svg) so posters load offline with zero broken images.
type MetadataServer struct {
	server       *http.Server
	baseURL      string
	tmdbBaseURL  string
	skyhookURL   string
	moviesByTMDB map[int]mockMovieMeta
	moviesByIMDb map[string]mockMovieMeta
	moviesList   []mockMovieMeta
	seriesByTVDB map[int]mockSeriesMeta
	seriesByTMDB map[int]mockSeriesMeta
	seriesByIMDb map[string]mockSeriesMeta
	seriesList   []mockSeriesMeta
	posterTitles map[string][2]string
}

// StartMetadataServer starts the local TMDB + SkyHook + SVG poster server on 127.0.0.1:0.
func StartMetadataServer() (*MetadataServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	baseURL := "http://" + ln.Addr().String()
	m := &MetadataServer{
		baseURL:      baseURL,
		tmdbBaseURL:  baseURL + "/tmdb",
		skyhookURL:   baseURL + "/skyhook",
		moviesByTMDB: make(map[int]mockMovieMeta),
		moviesByIMDb: make(map[string]mockMovieMeta),
		seriesByTVDB: make(map[int]mockSeriesMeta),
		seriesByTMDB: make(map[int]mockSeriesMeta),
		seriesByIMDb: make(map[string]mockSeriesMeta),
		posterTitles: make(map[string][2]string),
	}
	m.seedCatalog()

	mux := http.NewServeMux()
	mux.HandleFunc("/posters/", m.handlePoster)
	mux.HandleFunc("/tmdb/", m.handleTMDB)
	mux.HandleFunc("/skyhook/", m.handleSkyHook)

	m.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = m.server.Serve(ln)
	}()

	return m, nil
}

// TMDBBaseURL returns the base URL suitable for TELECINE_TMDB_BASE_URL.
func (m *MetadataServer) TMDBBaseURL() string {
	return m.tmdbBaseURL
}

// SkyHookBaseURL returns the base URL suitable for TELECINE_SKYHOOK_BASE_URL.
func (m *MetadataServer) SkyHookBaseURL() string {
	return m.skyhookURL
}

// PosterURL returns a full local HTTP SVG poster URL served by this server.
func (m *MetadataServer) PosterURL(slug string) string {
	return fmt.Sprintf("%s/posters/%s.svg", m.baseURL, slug)
}

// Close shuts down the metadata server.
func (m *MetadataServer) Close() error {
	return m.server.Close()
}

func (m *MetadataServer) seedCatalog() {
	movies := []mockMovieMeta{
		{
			TMDBID:        693134,
			IMDbID:        "tt15239678",
			Title:         "Dune: Part Two",
			Year:          2024,
			ReleaseDate:   "2024-03-01",
			DigitalDate:   "2024-04-16",
			Runtime:       166,
			Overview:      "Follow the mythic journey of Paul Atreides as he unites with Chani and the Fremen while on a path of revenge against the conspirators who destroyed his family.",
			Genres:        []string{"Science Fiction", "Adventure"},
			Studio:        "Legendary Pictures",
			Certification: "PG-13",
			VoteAverage:   8.3,
			VoteCount:     5400,
			Popularity:    320.5,
			PosterSlug:    "dune-part-two",
			AccentColor:   "#d97706",
		},
		{
			TMDBID:        329865,
			IMDbID:        "tt2543164",
			Title:         "Arrival",
			Year:          2016,
			ReleaseDate:   "2016-11-11",
			DigitalDate:   "2017-01-31",
			Runtime:       116,
			Overview:      "Taking place after alien crafts land around the world, an expert linguist is recruited by the military to determine whether they come in peace or are a threat.",
			Genres:        []string{"Drama", "Science Fiction", "Mystery"},
			Studio:        "Paramount Pictures",
			Certification: "PG-13",
			VoteAverage:   7.9,
			VoteCount:     17800,
			Popularity:    92.4,
			PosterSlug:    "arrival",
			AccentColor:   "#475569",
		},
		{
			TMDBID:        1437511,
			IMDbID:        "tt1437511",
			Title:         "How to Rob a Bank",
			Year:          2026,
			ReleaseDate:   "2026-01-16",
			DigitalDate:   "2026-02-20",
			Runtime:       118,
			Overview:      "A high-wire heist crew plans an audacious daylight score across three vaults while a relentless detective closes in on their trail.",
			Genres:        []string{"Crime", "Thriller", "Action"},
			Studio:        "Amazon MGM Studios",
			Certification: "R",
			VoteAverage:   7.6,
			VoteCount:     820,
			Popularity:    188.0,
			PosterSlug:    "how-to-rob-a-bank",
			AccentColor:   "#0f766e",
		},
	}

	for _, mv := range movies {
		m.moviesList = append(m.moviesList, mv)
		m.moviesByTMDB[mv.TMDBID] = mv
		m.moviesByIMDb[strings.ToLower(mv.IMDbID)] = mv
		m.posterTitles[mv.PosterSlug] = [2]string{mv.Title, mv.AccentColor}
	}

	sevEpisodes := []mockEpisodeMeta{
		{TVDBID: 8500001, SeasonNumber: 1, EpisodeNumber: 1, Title: "Good News About Hell", AirDate: "2022-02-18", Runtime: 57, Overview: "Mark is promoted to lead a team whose work memories are surgically divided from their personal lives."},
		{TVDBID: 8500002, SeasonNumber: 1, EpisodeNumber: 2, Title: "Half Loop", AirDate: "2022-02-18", Runtime: 55, Overview: "The team trains new hire Helly on macrodata refinement while Mark takes a day off to meet a former colleague."},
		{TVDBID: 8500003, SeasonNumber: 1, EpisodeNumber: 3, Title: "In Perpetuity", AirDate: "2022-02-25", Runtime: 56, Overview: "Mark takes the team on a field trip to the Perpetuity Wing as Helly continues to push back."},
		{TVDBID: 8500004, SeasonNumber: 1, EpisodeNumber: 4, Title: "The You You Are", AirDate: "2022-03-04", Runtime: 48, Overview: "Irving makes an intriguing discovery at work while Helly pursues a meeting with her Outie."},
		{TVDBID: 8500005, SeasonNumber: 1, EpisodeNumber: 5, Title: "The Grim Barbarity of Optics and Design", AirDate: "2022-03-11", Runtime: 45, Overview: "Irving and Dylan confront Burt as Mark tries to keep Helly safe."},
		{TVDBID: 8500006, SeasonNumber: 1, EpisodeNumber: 6, Title: "Hide and Seek", AirDate: "2022-03-18", Runtime: 47, Overview: "The team angers Cobel by forming an alliance with Optics and Design."},
		{TVDBID: 8500007, SeasonNumber: 1, EpisodeNumber: 7, Title: "Defiant Jazz", AirDate: "2022-03-25", Runtime: 50, Overview: "Mark and the team encounter new security measures from Cobel."},
		{TVDBID: 8500008, SeasonNumber: 1, EpisodeNumber: 8, Title: "What's for Dinner?", AirDate: "2022-04-01", Runtime: 47, Overview: "The team prepares a plan while Mark attends Devon and Ricken's party."},
		{TVDBID: 8500009, SeasonNumber: 1, EpisodeNumber: 9, Title: "The We We Are", AirDate: "2022-04-08", Runtime: 40, Overview: "The team discovers troubling truths on the outside."},
		{TVDBID: 8500010, SeasonNumber: 2, EpisodeNumber: 1, Title: "Hello, Ms. Cobel", AirDate: "2025-01-17", Runtime: 56, Overview: "Mark returns to work under different circumstances and discovers what changed."},
		{TVDBID: 8500011, SeasonNumber: 2, EpisodeNumber: 2, Title: "Goodbye, Mrs. Selvig", AirDate: "2025-01-24", Runtime: 48, Overview: "Outie Mark contemplates the meaning of a message."},
		{TVDBID: 8500012, SeasonNumber: 2, EpisodeNumber: 3, Title: "Who Is Alive?", AirDate: "2025-01-31", Runtime: 54, Overview: "Mark and Helly return to an old haunt while Irving and Dylan make separate discoveries."},
	}

	sev := mockSeriesMeta{
		TVDBID:        371980,
		TMDBID:        95396,
		IMDbID:        "tt11280740",
		Title:         "Severance",
		Slug:          "severance",
		Year:          2022,
		FirstAired:    "2022-02-18",
		Runtime:       50,
		Network:       "Apple TV+",
		Status:        "Continuing",
		Certification: "TV-MA",
		Overview:      "Mark leads a team of office workers whose memories have been surgically divided between their work and personal lives.",
		Genres:        []string{"Drama", "Mystery", "Sci-Fi"},
		RatingValue:   8.7,
		RatingCount:   245000,
		PosterSlug:    "severance",
		AccentColor:   "#1d4ed8",
		Seasons:       []int{1, 2},
		Episodes:      sevEpisodes,
	}

	m.seriesList = append(m.seriesList, sev)
	m.seriesByTVDB[sev.TVDBID] = sev
	m.seriesByTMDB[sev.TMDBID] = sev
	m.seriesByIMDb[strings.ToLower(sev.IMDbID)] = sev
	m.posterTitles[sev.PosterSlug] = [2]string{sev.Title, sev.AccentColor}
}

func (m *MetadataServer) handlePoster(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/posters/"), ".svg")
	label := strings.ReplaceAll(slug, "-", " ")
	accent := "#334155"
	if info, ok := m.posterTitles[slug]; ok {
		label = info[0]
		accent = info[1]
	} else if len(label) == 0 {
		label = "Telecine"
	}

	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="400" height="600" viewBox="0 0 400 600">
  <defs>
    <linearGradient id="bg" x1="0" y1="0" x2="1" y2="1">
      <stop offset="0%%" stop-color="#0f172a"/>
      <stop offset="100%%" stop-color="%s"/>
    </linearGradient>
  </defs>
  <rect width="400" height="600" fill="url(#bg)"/>
  <rect x="24" y="24" width="352" height="552" rx="12" fill="none" stroke="#ffffff" stroke-opacity="0.22" stroke-width="2"/>
  <text x="200" y="290" fill="#f8fafc" font-family="system-ui, sans-serif" font-size="28" font-weight="700" text-anchor="middle">%s</text>
  <text x="200" y="330" fill="#cbd5e1" font-family="system-ui, sans-serif" font-size="14" text-anchor="middle">TELECINE QA POSTER</text>
</svg>`, accent, xmlEscape(label))

	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(svg))
}

func (m *MetadataServer) handleTMDB(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/tmdb")
	q := r.URL.Query()

	switch {
	case path == "/search/movie":
		query := strings.ToLower(strings.TrimSpace(q.Get("query")))
		results := make([]map[string]any, 0)
		for _, mv := range m.moviesList {
			if query == "" || strings.Contains(strings.ToLower(mv.Title), query) {
				results = append(results, m.tmdbMovieSummary(mv))
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"results": results})

	case strings.HasPrefix(path, "/movie/"):
		idStr := strings.TrimPrefix(path, "/movie/")
		id, err := strconv.Atoi(strings.Split(idStr, "/")[0])
		if err != nil || id <= 0 {
			http.NotFound(w, r)
			return
		}
		mv, ok := m.moviesByTMDB[id]
		if !ok {
			mv = m.syntheticMovie(id)
		}
		writeJSON(w, http.StatusOK, m.tmdbMovieDetails(mv))

	case strings.HasPrefix(path, "/find/"):
		extID := strings.ToLower(strings.TrimPrefix(path, "/find/"))
		extSrc := strings.ToLower(strings.TrimSpace(q.Get("external_source")))
		movieRes := make([]map[string]any, 0)
		tvRes := make([]map[string]any, 0)
		switch extSrc {
		case "tvdb_id":
			if tvdbID, err := strconv.Atoi(extID); err == nil {
				if s, ok := m.seriesByTVDB[tvdbID]; ok {
					tvRes = append(tvRes, m.tmdbTVSummary(s))
				}
			}
		default:
			if mv, ok := m.moviesByIMDb[extID]; ok {
				movieRes = append(movieRes, m.tmdbMovieSummary(mv))
			}
			if s, ok := m.seriesByIMDb[extID]; ok {
				tvRes = append(tvRes, m.tmdbTVSummary(s))
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"movie_results": movieRes,
			"tv_results":    tvRes,
		})

	case path == "/search/tv":
		query := strings.ToLower(strings.TrimSpace(q.Get("query")))
		results := make([]map[string]any, 0)
		for _, s := range m.seriesList {
			if query == "" || strings.Contains(strings.ToLower(s.Title), query) {
				results = append(results, m.tmdbTVSummary(s))
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"results": results})

	case strings.HasPrefix(path, "/tv/"):
		parts := strings.Split(strings.TrimPrefix(path, "/tv/"), "/")
		tvID, err := strconv.Atoi(parts[0])
		if err != nil || tvID <= 0 {
			http.NotFound(w, r)
			return
		}
		s, ok := m.seriesByTMDB[tvID]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if len(parts) >= 3 && parts[1] == "season" {
			seasonNum, serr := strconv.Atoi(parts[2])
			if serr != nil {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusOK, m.tmdbSeasonDetails(s, seasonNum))
			return
		}
		writeJSON(w, http.StatusOK, m.tmdbTVDetails(s))

	default:
		http.NotFound(w, r)
	}
}

func (m *MetadataServer) handleSkyHook(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/skyhook")

	switch {
	case strings.HasPrefix(path, "/search/en"):
		term := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("term")))
		results := make([]map[string]any, 0)
		for _, s := range m.seriesList {
			switch {
			case strings.HasPrefix(term, "tvdb:"):
				idStr := strings.TrimPrefix(term, "tvdb:")
				if strconv.Itoa(s.TVDBID) == idStr {
					results = append(results, m.skyhookShow(s))
				}
			case strings.HasPrefix(term, "imdb:"):
				idStr := strings.TrimPrefix(term, "imdb:")
				if strings.EqualFold(s.IMDbID, idStr) {
					results = append(results, m.skyhookShow(s))
				}
			default:
				if term == "" || strings.Contains(strings.ToLower(s.Title), term) {
					results = append(results, m.skyhookShow(s))
				}
			}
		}
		writeJSON(w, http.StatusOK, results)

	case strings.HasPrefix(path, "/shows/en/"):
		idStr := strings.TrimPrefix(path, "/shows/en/")
		tvdbID, err := strconv.Atoi(strings.Split(idStr, "/")[0])
		if err != nil || tvdbID <= 0 {
			http.NotFound(w, r)
			return
		}
		s, ok := m.seriesByTVDB[tvdbID]
		if !ok {
			s = m.syntheticSeries(tvdbID)
		}
		writeJSON(w, http.StatusOK, m.skyhookShow(s))

	default:
		http.NotFound(w, r)
	}
}

func (m *MetadataServer) tmdbMovieSummary(mv mockMovieMeta) map[string]any {
	posterURL := m.PosterURL(mv.PosterSlug)
	return map[string]any{
		"id":                mv.TMDBID,
		"title":             mv.Title,
		"original_title":    mv.Title,
		"original_language": "en",
		"overview":          mv.Overview,
		"release_date":      mv.ReleaseDate,
		"poster_path":       posterURL,
		"backdrop_path":     posterURL,
		"popularity":        mv.Popularity,
		"vote_average":      mv.VoteAverage,
		"vote_count":        mv.VoteCount,
	}
}

func (m *MetadataServer) tmdbMovieDetails(mv mockMovieMeta) map[string]any {
	posterURL := m.PosterURL(mv.PosterSlug)
	genres := make([]map[string]any, 0, len(mv.Genres))
	for i, g := range mv.Genres {
		genres = append(genres, map[string]any{"id": i + 1, "name": g})
	}
	return map[string]any{
		"id":                   mv.TMDBID,
		"imdb_id":              mv.IMDbID,
		"title":                mv.Title,
		"original_title":       mv.Title,
		"original_language":    "en",
		"overview":             mv.Overview,
		"release_date":         mv.ReleaseDate,
		"runtime":              mv.Runtime,
		"status":               "Released",
		"homepage":             "",
		"poster_path":          posterURL,
		"backdrop_path":        posterURL,
		"popularity":           mv.Popularity,
		"vote_average":         mv.VoteAverage,
		"vote_count":           mv.VoteCount,
		"genres":               genres,
		"production_companies": []map[string]any{{"id": 1, "name": mv.Studio}},
		"external_ids":         map[string]any{"imdb_id": mv.IMDbID},
		"alternative_titles":   map[string]any{"titles": []any{}},
		"translations":         map[string]any{"translations": []any{}},
		"images": map[string]any{
			"posters":   []map[string]any{{"file_path": posterURL}},
			"backdrops": []map[string]any{{"file_path": posterURL}},
		},
		"release_dates": map[string]any{
			"results": []map[string]any{
				{
					"iso_3166_1": "US",
					"release_dates": []map[string]any{
						{"certification": mv.Certification, "iso_639_1": "en", "release_date": mv.ReleaseDate + "T00:00:00Z", "type": 3},
						{"certification": mv.Certification, "iso_639_1": "en", "release_date": mv.DigitalDate + "T00:00:00Z", "type": 4},
					},
				},
			},
		},
	}
}

func (m *MetadataServer) tmdbTVSummary(s mockSeriesMeta) map[string]any {
	posterURL := m.PosterURL(s.PosterSlug)
	return map[string]any{
		"id":                s.TMDBID,
		"name":              s.Title,
		"original_name":     s.Title,
		"original_language": "en",
		"overview":          s.Overview,
		"first_air_date":    s.FirstAired,
		"poster_path":       posterURL,
		"backdrop_path":     posterURL,
		"popularity":        180.0,
		"vote_average":      s.RatingValue,
		"vote_count":        s.RatingCount,
	}
}

func (m *MetadataServer) tmdbTVDetails(s mockSeriesMeta) map[string]any {
	posterURL := m.PosterURL(s.PosterSlug)
	genres := make([]map[string]any, 0, len(s.Genres))
	for i, g := range s.Genres {
		genres = append(genres, map[string]any{"id": i + 1, "name": g})
	}
	seasons := make([]map[string]any, 0, len(s.Seasons))
	for _, sn := range s.Seasons {
		seasons = append(seasons, map[string]any{
			"season_number": sn,
			"name":          fmt.Sprintf("Season %d", sn),
		})
	}
	return map[string]any{
		"id":                s.TMDBID,
		"name":              s.Title,
		"original_name":     s.Title,
		"original_language": "en",
		"overview":          s.Overview,
		"first_air_date":    s.FirstAired,
		"status":            "Returning Series",
		"episode_run_time":  []int{s.Runtime},
		"poster_path":       posterURL,
		"backdrop_path":     posterURL,
		"vote_average":      s.RatingValue,
		"vote_count":        s.RatingCount,
		"genres":            genres,
		"networks":          []map[string]any{{"id": 1, "name": s.Network}},
		"seasons":           seasons,
		"external_ids": map[string]any{
			"tvdb_id": s.TVDBID,
			"imdb_id": s.IMDbID,
		},
		"content_ratings": map[string]any{
			"results": []map[string]any{{"iso_3166_1": "US", "rating": s.Certification}},
		},
		"alternative_titles": map[string]any{"results": []any{}},
		"images": map[string]any{
			"posters":   []map[string]any{{"file_path": posterURL}},
			"backdrops": []map[string]any{{"file_path": posterURL}},
		},
	}
}

func (m *MetadataServer) tmdbSeasonDetails(s mockSeriesMeta, seasonNum int) map[string]any {
	eps := make([]map[string]any, 0)
	for _, ep := range s.Episodes {
		if ep.SeasonNumber != seasonNum {
			continue
		}
		eps = append(eps, map[string]any{
			"season_number":  ep.SeasonNumber,
			"episode_number": ep.EpisodeNumber,
			"name":           ep.Title,
			"overview":       ep.Overview,
			"air_date":       ep.AirDate,
			"runtime":        ep.Runtime,
		})
	}
	return map[string]any{
		"season_number": seasonNum,
		"episodes":      eps,
	}
}

func (m *MetadataServer) skyhookShow(s mockSeriesMeta) map[string]any {
	posterURL := m.PosterURL(s.PosterSlug)
	seasons := make([]map[string]any, 0, len(s.Seasons))
	for _, sn := range s.Seasons {
		seasons = append(seasons, map[string]any{"seasonNumber": sn})
	}
	episodes := make([]map[string]any, 0, len(s.Episodes))
	for _, ep := range s.Episodes {
		episodes = append(episodes, map[string]any{
			"tvdbShowId":    s.TVDBID,
			"tvdbId":        ep.TVDBID,
			"seasonNumber":  ep.SeasonNumber,
			"episodeNumber": ep.EpisodeNumber,
			"title":         ep.Title,
			"airDate":       ep.AirDate,
			"airDateUtc":    ep.AirDate + "T05:00:00Z",
			"runtime":       ep.Runtime,
			"overview":      ep.Overview,
		})
	}
	return map[string]any{
		"tvdbId":           s.TVDBID,
		"tmdbId":           s.TMDBID,
		"imdbId":           s.IMDbID,
		"title":            s.Title,
		"originalTitle":    s.Title,
		"slug":             s.Slug,
		"originalLanguage": "eng",
		"language":         "eng",
		"firstAired":       s.FirstAired,
		"year":             s.Year,
		"overview":         s.Overview,
		"runtime":          s.Runtime,
		"status":           s.Status,
		"airTime":          "21:00",
		"network":          s.Network,
		"genres":           s.Genres,
		"contentRating":    s.Certification,
		"rating": map[string]any{
			"count": s.RatingCount,
			"value": fmt.Sprintf("%.1f", s.RatingValue),
		},
		"images": []map[string]any{
			{"coverType": "poster", "url": posterURL, "remoteUrl": posterURL},
			{"coverType": "fanart", "url": posterURL, "remoteUrl": posterURL},
		},
		"seasons":  seasons,
		"episodes": episodes,
	}
}

func (m *MetadataServer) syntheticMovie(tmdbID int) mockMovieMeta {
	return mockMovieMeta{
		TMDBID:        tmdbID,
		IMDbID:        fmt.Sprintf("tt%07d", tmdbID),
		Title:         fmt.Sprintf("Archive Film %d", tmdbID),
		Year:          2020,
		ReleaseDate:   "2020-06-15",
		DigitalDate:   "2020-09-01",
		Runtime:       110,
		Overview:      "Migrated archive film fixture from QA sandbox.",
		Genres:        []string{"Drama"},
		Studio:        "QA Pictures",
		Certification: "PG-13",
		VoteAverage:   7.2,
		VoteCount:     500,
		Popularity:    25.0,
		PosterSlug:    fmt.Sprintf("movie-%d", tmdbID),
		AccentColor:   "#334155",
	}
}

func (m *MetadataServer) syntheticSeries(tvdbID int) mockSeriesMeta {
	eps := make([]mockEpisodeMeta, 0, 10)
	for e := 1; e <= 10; e++ {
		eps = append(eps, mockEpisodeMeta{
			TVDBID:        tvdbID*100 + e,
			SeasonNumber:  1,
			EpisodeNumber: e,
			Title:         fmt.Sprintf("Episode %d", e),
			AirDate:       fmt.Sprintf("2021-01-%02d", e),
			Runtime:       45,
			Overview:      "Migrated archive episode fixture.",
		})
	}
	return mockSeriesMeta{
		TVDBID:        tvdbID,
		TMDBID:        tvdbID,
		IMDbID:        fmt.Sprintf("tt%07d", tvdbID),
		Title:         fmt.Sprintf("Archive Series %d", tvdbID),
		Slug:          fmt.Sprintf("archive-series-%d", tvdbID),
		Year:          2021,
		FirstAired:    "2021-01-01",
		Runtime:       45,
		Network:       "QA Network",
		Status:        "Continuing",
		Certification: "TV-14",
		Overview:      "Migrated archive series fixture from QA sandbox.",
		Genres:        []string{"Drama"},
		RatingValue:   7.8,
		RatingCount:   1200,
		PosterSlug:    fmt.Sprintf("series-%d", tvdbID),
		AccentColor:   "#1e3a8a",
		Seasons:       []int{1},
		Episodes:      eps,
	}
}
