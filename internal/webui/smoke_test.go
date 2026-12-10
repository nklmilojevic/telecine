package webui_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/api/prowlarr"
	"github.com/nklmilojevic/telecine/internal/api/sonarr"
	v3 "github.com/nklmilojevic/telecine/internal/api/v3"
	"github.com/nklmilojevic/telecine/internal/config"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/indexer"
	"github.com/nklmilojevic/telecine/internal/library"
	"github.com/nklmilojevic/telecine/internal/metadata"
	"github.com/nklmilojevic/telecine/internal/notify"
	"github.com/nklmilojevic/telecine/internal/organizer"
	"github.com/nklmilojevic/telecine/internal/scheduler"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
	"github.com/nklmilojevic/telecine/internal/webui"
)

type smokeMetadata struct {
	movies map[int]domain.Movie
}

func (m *smokeMetadata) Search(_ context.Context, query string) ([]domain.Movie, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []domain.Movie
	for _, mv := range m.movies {
		if q == "" || strings.Contains(strings.ToLower(mv.Title), q) {
			out = append(out, mv)
		}
	}
	return out, nil
}

func (m *smokeMetadata) LookupTMDB(_ context.Context, tmdbID int) (*domain.Movie, error) {
	mv, ok := m.movies[tmdbID]
	if !ok {
		return nil, metadata.ErrNotFound
	}
	cp := mv
	return &cp, nil
}

func (m *smokeMetadata) LookupIMDB(_ context.Context, _ string) (*domain.Movie, error) {
	return nil, metadata.ErrNotFound
}

func (m *smokeMetadata) Collection(_ context.Context, _ int) (*domain.Collection, error) {
	return nil, metadata.ErrNotFound
}

type smokeTVMetadata struct {
	series map[int]metadata.TVSeriesDetails
}

func (m *smokeTVMetadata) SearchSeries(_ context.Context, query string) ([]domain.Series, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []domain.Series
	for _, details := range m.series {
		if q == "" || strings.Contains(strings.ToLower(details.Series.Title), q) {
			out = append(out, details.Series)
		}
	}
	return out, nil
}

func (m *smokeTVMetadata) LookupTVDB(_ context.Context, tvdbID int) (*metadata.TVSeriesDetails, error) {
	details, ok := m.series[tvdbID]
	if !ok {
		return nil, metadata.ErrNotFound
	}
	cp := details
	cp.Episodes = append([]domain.Episode(nil), details.Episodes...)
	cp.Series.Seasons = append([]domain.Season(nil), details.Series.Seasons...)
	return &cp, nil
}

func (m *smokeTVMetadata) LookupIMDBSeries(_ context.Context, imdbID string) (*metadata.TVSeriesDetails, error) {
	norm := strings.ToLower(strings.TrimSpace(imdbID))
	for _, details := range m.series {
		if strings.ToLower(details.Series.IMDbID) == norm {
			cp := details
			cp.Episodes = append([]domain.Episode(nil), details.Episodes...)
			cp.Series.Seasons = append([]domain.Season(nil), details.Series.Seasons...)
			return &cp, nil
		}
	}
	return nil, metadata.ErrNotFound
}

type smokeProber struct{}

func (smokeProber) Probe(_ context.Context, _ string) (*domain.MediaInfo, error) {
	return &domain.MediaInfo{
		SchemaRevision: 16,
		VideoFormat:    "HEVC",
		VideoBitDepth:  10,
		VideoHDRFormat: domain.HDRFormatDolbyVisionHDR10,
		AudioCodec:     "TrueHD Atmos",
		AudioChannels:  8,
		Resolution:     "3840x2160",
	}, nil
}

type smokeIndexer struct {
	cfg           domain.IndexerConfig
	movieReleases []domain.ReleaseInfo
	tvReleases    []domain.ReleaseInfo
}

var _ indexer.SearchClient = (*smokeIndexer)(nil)

func (i *smokeIndexer) Config() domain.IndexerConfig { return i.cfg }

func (i *smokeIndexer) Test(_ context.Context) (*indexer.Capabilities, error) {
	return &indexer.Capabilities{
		SearchAvailable:      true,
		MovieSearchAvailable: true,
		TVSearchAvailable:    true,
		SupportsTMDBID:       true,
		SupportsIMDbID:       true,
		SupportsTVDBID:       true,
		Categories: []indexer.Category{
			{ID: 2000, Name: "Movies"},
			{ID: 5000, Name: "TV"},
		},
	}, nil
}

func (i *smokeIndexer) FetchRSS(_ context.Context) ([]domain.ReleaseInfo, error) {
	return i.movieReleases, nil
}

func (i *smokeIndexer) FetchRSSTV(_ context.Context) ([]domain.ReleaseInfo, error) {
	return i.tvReleases, nil
}

func (i *smokeIndexer) SearchMovie(_ context.Context, _ indexer.MovieQuery) ([]domain.ReleaseInfo, error) {
	return i.movieReleases, nil
}

func (i *smokeIndexer) SearchTV(_ context.Context, q indexer.TVSearchQuery) ([]domain.ReleaseInfo, error) {
	needle := strings.ToLower(strings.TrimSpace(q.Title))
	var out []domain.ReleaseInfo
	for _, r := range i.tvReleases {
		if needle != "" && !strings.Contains(strings.ToLower(r.Title), strings.ReplaceAll(needle, " ", ".")) &&
			!strings.Contains(strings.ToLower(r.Title), needle) {
			continue
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		return i.tvReleases, nil
	}
	return out, nil
}

func (i *smokeIndexer) SearchGeneral(ctx context.Context, q indexer.SearchQuery) ([]domain.ReleaseInfo, error) {
	parsed, err := i.SearchParsed(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]domain.ReleaseInfo, 0, len(parsed))
	for _, p := range parsed {
		out = append(out, p.Release)
	}
	return out, nil
}

func (i *smokeIndexer) SearchParsed(_ context.Context, q indexer.SearchQuery) ([]indexer.ParsedRelease, error) {
	term := strings.ToLower(strings.TrimSpace(q.Query))
	matchTerm := func(title string) bool {
		if term == "" {
			return true
		}
		lt := strings.ToLower(title)
		return strings.Contains(lt, term) || strings.Contains(lt, strings.ReplaceAll(term, " ", "."))
	}

	var out []indexer.ParsedRelease
	if q.MediaType != domain.MediaTypeSeries && q.Type != indexer.QueryTypeTVSearch {
		for _, r := range i.movieReleases {
			if matchTerm(r.Title) {
				out = append(out, indexer.ParsedRelease{
					Release: r,
					Attrs: indexer.ReleaseAttrs{
						Categories: []int{2000, 2040},
					},
				})
			}
		}
	}
	if q.MediaType != domain.MediaTypeMovie && q.Type != indexer.QueryTypeMovie {
		for _, r := range i.tvReleases {
			if matchTerm(r.Title) {
				out = append(out, indexer.ParsedRelease{
					Release: r,
					Attrs: indexer.ReleaseAttrs{
						Categories: []int{5000, 5040},
					},
				})
			}
		}
	}
	return out, nil
}

func (i *smokeIndexer) FetchRSSParsed(_ context.Context, mediaType domain.MediaType) ([]indexer.ParsedRelease, error) {
	src := i.movieReleases
	cats := []int{2000}
	if mediaType == domain.MediaTypeSeries {
		src = i.tvReleases
		cats = []int{5000}
	}
	out := make([]indexer.ParsedRelease, 0, len(src))
	for _, r := range src {
		out = append(out, indexer.ParsedRelease{
			Release: r,
			Attrs:   indexer.ReleaseAttrs{Categories: cats},
		})
	}
	return out, nil
}

func (i *smokeIndexer) FetchDownload(_ context.Context, _ string) (*indexer.DownloadedPayload, error) {
	return &indexer.DownloadedPayload{
		Protocol: domain.ProtocolTorrent,
		Filename: "test.torrent",
		Data:     []byte("d8:announce0:e"),
	}, nil
}

type smokeDL struct{ cfg domain.DownloadClientConfig }

func (d *smokeDL) Config() domain.DownloadClientConfig { return d.cfg }
func (d *smokeDL) Protocol() domain.Protocol           { return domain.ProtocolTorrent }
func (d *smokeDL) Test(_ context.Context) (*download.ClientInfo, error) {
	return &download.ClientInfo{Name: d.cfg.Name, Version: "5.0.0"}, nil
}
func (d *smokeDL) Add(_ context.Context, _ download.AddRequest) (string, error) {
	return "dl-1", nil
}
func (d *smokeDL) GetItems(_ context.Context) ([]download.DownloadItem, error) {
	return nil, nil
}
func (d *smokeDL) RemoveItem(_ context.Context, _ string, _ bool) error { return nil }
func (d *smokeDL) MarkItemAsImported(_ context.Context, _ string) error { return nil }

type smokeNotifier struct{ cfg domain.NotificationConfig }

func (n *smokeNotifier) Config() domain.NotificationConfig              { return n.cfg }
func (n *smokeNotifier) Test(_ context.Context) error                   { return nil }
func (n *smokeNotifier) Notify(_ context.Context, _ notify.Event) error { return nil }

type smokeArtSpec struct {
	Title    string
	Subtitle string
	BgA      string
	BgB      string
	Accent   string
}

var smokeArtCatalog = map[string]smokeArtSpec{
	"inception": {
		Title:    "INCEPTION",
		Subtitle: "2010 · WARNER BROS.",
		BgA:      "#0f172a",
		BgB:      "#1e293b",
		Accent:   "#e5a00d",
	},
	"interstellar": {
		Title:    "INTERSTELLAR",
		Subtitle: "2014 · PARAMOUNT",
		BgA:      "#111827",
		BgB:      "#1e1b4b",
		Accent:   "#38bdf8",
	},
	"dune": {
		Title:    "DUNE",
		Subtitle: "2021 · LEGENDARY",
		BgA:      "#27160c",
		BgB:      "#18120e",
		Accent:   "#f59e0b",
	},
	"breaking-bad": {
		Title:    "BREAKING BAD",
		Subtitle: "2008 · AMC",
		BgA:      "#092218",
		BgB:      "#111916",
		Accent:   "#34d399",
	},
	"severance": {
		Title:    "SEVERANCE",
		Subtitle: "2022 · APPLE TV+",
		BgA:      "#0d1f2d",
		BgB:      "#131924",
		Accent:   "#38bdf8",
	},
	"andor": {
		Title:    "ANDOR",
		Subtitle: "2022 · DISNEY+",
		BgA:      "#231214",
		BgB:      "#14161f",
		Accent:   "#fb7185",
	},
	"the-bear": {
		Title:    "THE BEAR",
		Subtitle: "2022 · FX",
		BgA:      "#1f172a",
		BgB:      "#13151b",
		Accent:   "#f5b82e",
	},
}

func serveSmokeArt(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/smoke-art/")
	rel = strings.TrimSuffix(rel, ".svg")
	parts := strings.SplitN(rel, "/", 2)
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	kind, slug := parts[0], parts[1]
	spec, ok := smokeArtCatalog[slug]
	if !ok {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")

	if kind == "fanart" {
		_, _ = fmt.Fprintf(w, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1280 720" width="1280" height="720">
  <defs>
    <linearGradient id="g" x1="0" y1="0" x2="1" y2="1">
      <stop offset="0%%" stop-color="%s"/>
      <stop offset="100%%" stop-color="%s"/>
    </linearGradient>
  </defs>
  <rect width="1280" height="720" fill="url(#g)"/>
  <circle cx="1020" cy="220" r="260" fill="%s" opacity="0.10"/>
  <rect x="96" y="510" width="72" height="4" rx="2" fill="%s"/>
  <text x="96" y="575" fill="#eef0f4" font-family="system-ui,-apple-system,sans-serif" font-size="56" font-weight="700" letter-spacing="2">%s</text>
  <text x="96" y="618" fill="#8e96a6" font-family="system-ui,-apple-system,sans-serif" font-size="22" letter-spacing="3">%s</text>
</svg>`, spec.BgA, spec.BgB, spec.Accent, spec.Accent, spec.Title, spec.Subtitle)
		return
	}

	_, _ = fmt.Fprintf(w, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 400 600" width="400" height="600">
  <defs>
    <linearGradient id="g" x1="0" y1="0" x2="0.8" y2="1">
      <stop offset="0%%" stop-color="%s"/>
      <stop offset="100%%" stop-color="%s"/>
    </linearGradient>
  </defs>
  <rect width="400" height="600" fill="url(#g)"/>
  <circle cx="310" cy="140" r="140" fill="%s" opacity="0.12"/>
  <rect x="36" y="44" width="56" height="4" rx="2" fill="%s"/>
  <text x="36" y="340" fill="#eef0f4" font-family="system-ui,-apple-system,sans-serif" font-size="34" font-weight="700" letter-spacing="1.5">%s</text>
  <text x="36" y="376" fill="#8e96a6" font-family="system-ui,-apple-system,sans-serif" font-size="14" letter-spacing="2">%s</text>
  <rect x="36" y="544" width="328" height="1" fill="#ffffff" opacity="0.10"/>
  <text x="36" y="568" fill="%s" font-family="ui-monospace,monospace" font-size="12" letter-spacing="2">TELECINE</text>
</svg>`, spec.BgA, spec.BgB, spec.Accent, spec.Accent, spec.Title, spec.Subtitle, spec.Accent)
}

func smokeImages(slug string) []domain.Image {
	return []domain.Image{
		{
			CoverType: domain.ImageTypePoster,
			URL:       "/smoke-art/poster/" + slug + ".svg",
			RemoteURL: "/smoke-art/poster/" + slug + ".svg",
		},
		{
			CoverType: domain.ImageTypeFanart,
			URL:       "/smoke-art/fanart/" + slug + ".svg",
			RemoteURL: "/smoke-art/fanart/" + slug + ".svg",
		},
	}
}

func TestHeadlessChromeSmoke(t *testing.T) {
	if os.Getenv("TELECINE_UI_SMOKE") != "1" {
		t.Skip("set TELECINE_UI_SMOKE=1 to run headless Chrome UI smoke test")
	}

	ctx := context.Background()
	tmpDir := t.TempDir()
	moviesDir := filepath.Join(tmpDir, "movies")
	tvDir := filepath.Join(tmpDir, "tv")
	downloadsDir := filepath.Join(tmpDir, "downloads")
	for _, dir := range []string{moviesDir, tvDir, downloadsDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	st, err := store.Open(ctx, filepath.Join(tmpDir, "telecine.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC()
	nowFn := func() time.Time { return now }
	inCinemas := now.Add(-120 * 24 * time.Hour)

	// Compute dates in the current local Monday..Sunday week so /calendar is always populated.
	localNow := time.Now()
	weekOffset := (int(localNow.Weekday()) + 6) % 7
	mondayLocal := time.Date(localNow.Year(), localNow.Month(), localNow.Day()-weekOffset, 18, 0, 0, 0, localNow.Location())
	tuesdayUTC := mondayLocal.AddDate(0, 0, 1).UTC()
	wednesdayUTC := mondayLocal.AddDate(0, 0, 2).UTC()
	thursdayUTC := mondayLocal.AddDate(0, 0, 3).UTC()
	fridayUTC := mondayLocal.AddDate(0, 0, 4).UTC()
	pastEp1 := now.Add(-60 * 24 * time.Hour)
	pastEp2 := now.Add(-53 * 24 * time.Hour)
	pastEp3 := now.Add(-46 * 24 * time.Hour)
	pastEp4 := now.Add(-14 * 24 * time.Hour)

	meta := &smokeMetadata{
		movies: map[int]domain.Movie{
			27205: {
				TMDBID:        27205,
				IMDbID:        "tt1375666",
				Title:         "Inception",
				SortTitle:     "inception",
				CleanTitle:    "inception",
				Year:          2010,
				Runtime:       148,
				Overview:      "A thief who steals corporate secrets through the use of dream-sharing technology.",
				Status:        domain.MovieStatusReleased,
				Certification: "PG-13",
				Studio:        "Warner Bros.",
				Genres:        []string{"Action", "Science Fiction"},
				Images:        smokeImages("inception"),
				InCinemas:     &inCinemas,
				Ratings: domain.Ratings{
					IMDb: &domain.Rating{Value: 8.8, Votes: 2400000, Type: domain.RatingTypeUser},
					TMDB: &domain.Rating{Value: 8.4, Votes: 35000, Type: domain.RatingTypeUser},
				},
			},
			157336: {
				TMDBID:        157336,
				IMDbID:        "tt0816692",
				Title:         "Interstellar",
				SortTitle:     "interstellar",
				CleanTitle:    "interstellar",
				Year:          2014,
				Runtime:       169,
				Overview:      "Explorers travel through a wormhole in space in an attempt to ensure humanity's survival.",
				Status:        domain.MovieStatusReleased,
				Certification: "PG-13",
				Studio:        "Paramount",
				Genres:        []string{"Adventure", "Drama", "Science Fiction"},
				Images:        smokeImages("interstellar"),
				InCinemas:     &inCinemas,
			},
			438631: {
				TMDBID:        438631,
				IMDbID:        "tt1160419",
				Title:         "Dune",
				SortTitle:     "dune",
				CleanTitle:    "dune",
				Year:          2021,
				Runtime:       155,
				Overview:      "Paul Atreides arrives on Arrakis after his father accepts the stewardship of the dangerous planet.",
				Status:        domain.MovieStatusReleased,
				Certification: "PG-13",
				Studio:        "Legendary",
				Genres:        []string{"Science Fiction", "Adventure"},
				Images:        smokeImages("dune"),
				InCinemas:     &inCinemas,
			},
		},
	}

	tvMeta := &smokeTVMetadata{
		series: map[int]metadata.TVSeriesDetails{
			81189: {
				Series: domain.Series{
					TVDBID:        81189,
					TMDBID:        1396,
					IMDbID:        "tt0903747",
					Title:         "Breaking Bad",
					SortTitle:     "breaking bad",
					CleanTitle:    "breakingbad",
					TitleSlug:     "breaking-bad",
					Year:          2008,
					Runtime:       47,
					Network:       "AMC",
					Certification: "TV-MA",
					Overview:      "A chemistry teacher diagnosed with inoperable lung cancer turns to manufacturing and selling methamphetamine with a former student.",
					Status:        domain.SeriesStatusEnded,
					SeriesType:    domain.SeriesTypeStandard,
					Genres:        []string{"Crime", "Drama", "Thriller"},
					Images:        smokeImages("breaking-bad"),
					Ratings: domain.Ratings{
						IMDb: &domain.Rating{Value: 9.5, Votes: 2100000, Type: domain.RatingTypeUser},
					},
					Seasons: []domain.Season{
						{SeasonNumber: 1, Monitored: true},
						{SeasonNumber: 2, Monitored: true},
					},
				},
				Episodes: []domain.Episode{
					{TVDBID: 349232, SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot", AirDate: pastEp1.Format("2006-01-02"), AirDateUTC: &pastEp1, Runtime: 58, Monitored: true},
					{TVDBID: 349233, SeasonNumber: 1, EpisodeNumber: 2, Title: "Cat's in the Bag...", AirDate: pastEp2.Format("2006-01-02"), AirDateUTC: &pastEp2, Runtime: 48, Monitored: true},
					{TVDBID: 349234, SeasonNumber: 1, EpisodeNumber: 3, Title: "...And the Bag's in the River", AirDate: pastEp3.Format("2006-01-02"), AirDateUTC: &pastEp3, Runtime: 48, Monitored: true},
					{TVDBID: 406259, SeasonNumber: 2, EpisodeNumber: 1, Title: "Seven Thirty-Seven", AirDate: pastEp4.Format("2006-01-02"), AirDateUTC: &pastEp4, Runtime: 47, Monitored: true},
					{TVDBID: 406260, SeasonNumber: 2, EpisodeNumber: 2, Title: "Grilled", AirDate: pastEp4.Add(48 * time.Hour).Format("2006-01-02"), AirDateUTC: ptrTime(pastEp4.Add(48 * time.Hour)), Runtime: 47, Monitored: true},
					{TVDBID: 406261, SeasonNumber: 2, EpisodeNumber: 3, Title: "Bit by a Dead Bee", AirDate: tuesdayUTC.Format("2006-01-02"), AirDateUTC: &tuesdayUTC, Runtime: 47, Monitored: true},
				},
			},
			371980: {
				Series: domain.Series{
					TVDBID:        371980,
					TMDBID:        95396,
					IMDbID:        "tt11280740",
					Title:         "Severance",
					SortTitle:     "severance",
					CleanTitle:    "severance",
					TitleSlug:     "severance",
					Year:          2022,
					Runtime:       52,
					Network:       "Apple TV+",
					Certification: "TV-MA",
					Overview:      "Mark leads a team of office workers whose memories have been surgically divided between their work and personal lives.",
					Status:        domain.SeriesStatusContinuing,
					SeriesType:    domain.SeriesTypeStandard,
					Genres:        []string{"Drama", "Mystery", "Sci-Fi"},
					Images:        smokeImages("severance"),
					Ratings: domain.Ratings{
						IMDb: &domain.Rating{Value: 8.7, Votes: 280000, Type: domain.RatingTypeUser},
					},
					Seasons: []domain.Season{
						{SeasonNumber: 2, Monitored: true},
					},
				},
				Episodes: []domain.Episode{
					{TVDBID: 900101, SeasonNumber: 2, EpisodeNumber: 1, Title: "Hello, Ms. Cobel", AirDate: pastEp4.Format("2006-01-02"), AirDateUTC: &pastEp4, Runtime: 54, Monitored: true},
					{TVDBID: 900102, SeasonNumber: 2, EpisodeNumber: 2, Title: "Goodbye, Mrs. Selvig", AirDate: mondayLocal.UTC().Format("2006-01-02"), AirDateUTC: ptrTime(mondayLocal.UTC()), Runtime: 50, Monitored: true},
					{TVDBID: 900103, SeasonNumber: 2, EpisodeNumber: 3, Title: "Who Is Alive?", AirDate: wednesdayUTC.Format("2006-01-02"), AirDateUTC: &wednesdayUTC, Runtime: 51, Monitored: true},
					{TVDBID: 900104, SeasonNumber: 2, EpisodeNumber: 4, Title: "Woe's Hollow", AirDate: fridayUTC.Format("2006-01-02"), AirDateUTC: &fridayUTC, Runtime: 53, Monitored: true},
				},
			},
			393189: {
				Series: domain.Series{
					TVDBID:        393189,
					TMDBID:        83867,
					IMDbID:        "tt9253284",
					Title:         "Andor",
					SortTitle:     "andor",
					CleanTitle:    "andor",
					TitleSlug:     "andor",
					Year:          2022,
					Runtime:       45,
					Network:       "Disney+",
					Certification: "TV-14",
					Overview:      "In an era filled with danger, deception and intrigue, Cassian Andor embarks on a path that is destined to turn him into a rebel hero.",
					Status:        domain.SeriesStatusContinuing,
					SeriesType:    domain.SeriesTypeStandard,
					Genres:        []string{"Action", "Adventure", "Sci-Fi"},
					Images:        smokeImages("andor"),
					Ratings: domain.Ratings{
						IMDb: &domain.Rating{Value: 8.4, Votes: 195000, Type: domain.RatingTypeUser},
					},
					Seasons: []domain.Season{
						{SeasonNumber: 2, Monitored: true},
					},
				},
				Episodes: []domain.Episode{
					{TVDBID: 910101, SeasonNumber: 2, EpisodeNumber: 1, Title: "One Year Later", AirDate: pastEp4.Format("2006-01-02"), AirDateUTC: &pastEp4, Runtime: 48, Monitored: true},
					{TVDBID: 910102, SeasonNumber: 2, EpisodeNumber: 2, Title: "Sagrona Teema", AirDate: thursdayUTC.Format("2006-01-02"), AirDateUTC: &thursdayUTC, Runtime: 44, Monitored: true},
				},
			},
			403294: {
				Series: domain.Series{
					TVDBID:        403294,
					TMDBID:        136315,
					IMDbID:        "tt14452776",
					Title:         "The Bear",
					SortTitle:     "bear",
					CleanTitle:    "thebear",
					TitleSlug:     "the-bear",
					Year:          2022,
					Runtime:       35,
					Network:       "FX",
					Certification: "TV-MA",
					Overview:      "A young chef from the fine dining world returns to Chicago to run his family sandwich shop.",
					Status:        domain.SeriesStatusContinuing,
					SeriesType:    domain.SeriesTypeStandard,
					Genres:        []string{"Comedy", "Drama"},
					Images:        smokeImages("the-bear"),
					Seasons: []domain.Season{
						{SeasonNumber: 1, Monitored: true},
					},
				},
				Episodes: []domain.Episode{
					{TVDBID: 920101, SeasonNumber: 1, EpisodeNumber: 1, Title: "System", AirDate: pastEp1.Format("2006-01-02"), AirDateUTC: &pastEp1, Runtime: 30, Monitored: true},
				},
			},
		},
	}

	builder := organizer.NewBuilder(organizer.DefaultNamingConfig())
	libSvc, err := library.NewService(library.ServiceConfig{
		Store:     st,
		Provider:  meta,
		Organizer: builder,
		Now:       nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	seriesSvc := library.NewSeriesService(st, tvMeta, library.WithSeriesClock(nowFn))

	// Seed Movie + Series Root Folders & Quality Profile
	wq := st.WriteQueries()
	if _, err := wq.CreateRootFolder(ctx, sqlc.CreateRootFolderParams{Path: moviesDir}); err != nil {
		t.Fatal(err)
	}
	if _, err := wq.CreateRootFolderWithMediaType(ctx, sqlc.CreateRootFolderWithMediaTypeParams{
		Path:       tvDir,
		Accessible: 1,
		MediaType:  string(domain.MediaTypeSeries),
		CreatedAt:  now.Format(time.RFC3339),
		UpdatedAt:  now.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	itemsJSON, _ := json.Marshal([]domain.QualityProfileItem{
		{Quality: &domain.QualityBluray1080p, Allowed: true},
		{Quality: &domain.QualityBluray2160p, Allowed: true},
	})
	qpRow, err := wq.CreateQualityProfile(ctx, sqlc.CreateQualityProfileParams{
		Name:            "UHD + HD",
		UpgradeAllowed:  1,
		Cutoff:          int64(domain.QualityBluray2160p.ID),
		ItemsJson:       string(itemsJSON),
		FormatItemsJson: "[]",
		LanguageID:      int64(domain.LanguageEnglish.ID),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Add Inception + Interstellar
	m1, err := libSvc.AddMovie(ctx, library.AddMovieRequest{
		TMDBID:              27205,
		QualityProfileID:    qpRow.ID,
		RootFolderPath:      moviesDir,
		MinimumAvailability: domain.MovieStatusAnnounced,
		Monitored:           true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := libSvc.AddMovie(ctx, library.AddMovieRequest{
		TMDBID:              157336,
		QualityProfileID:    qpRow.ID,
		RootFolderPath:      moviesDir,
		MinimumAvailability: domain.MovieStatusAnnounced,
		Monitored:           true,
	}); err != nil {
		t.Fatal(err)
	}

	// Seed MovieFile + MediaInfo for Inception (id=1)
	qBytes, _ := json.Marshal(domain.NewQualityModel(domain.QualityBluray2160p, domain.Revision{Version: 1}))
	qHDBytes, _ := json.Marshal(domain.NewQualityModel(domain.QualityBluray1080p, domain.Revision{Version: 1}))
	lBytes, _ := json.Marshal([]domain.Language{domain.LanguageEnglish})
	miBytes, _ := json.Marshal(&domain.MediaInfo{
		SchemaRevision: 16,
		VideoFormat:    "HEVC",
		VideoBitDepth:  10,
		VideoHDRFormat: domain.HDRFormatDolbyVisionHDR10,
		AudioCodec:     "TrueHD Atmos",
		AudioChannels:  8,
		Resolution:     "3840x2160",
	})
	if _, err := wq.CreateMovieFile(ctx, sqlc.CreateMovieFileParams{
		MovieID:       m1.ID,
		RelativePath:  "Inception (2010) [Bluray-2160p].mkv",
		Path:          filepath.Join(m1.Path, "Inception (2010) [Bluray-2160p].mkv"),
		Size:          48_500_000_000,
		DateAdded:     now.Format(time.RFC3339),
		ReleaseGroup:  "FraMeSToR",
		Edition:       "IMAX",
		QualityJson:   string(qBytes),
		LanguagesJson: string(lBytes),
		MediaInfoJson: sql.NullString{String: string(miBytes), Valid: true},
	}); err != nil {
		t.Fatal(err)
	}

	// Add 3 TV Series (Breaking Bad id=1, Severance id=2, Andor id=3)
	ser1, err := seriesSvc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           81189,
		QualityProfileID: qpRow.ID,
		RootFolderPath:   tvDir,
		SeriesType:       domain.SeriesTypeStandard,
		Monitored:        true,
		SeasonFolder:     true,
		MonitorOption:    "all",
	})
	if err != nil {
		t.Fatal(err)
	}
	ser2, err := seriesSvc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           371980,
		QualityProfileID: qpRow.ID,
		RootFolderPath:   tvDir,
		SeriesType:       domain.SeriesTypeStandard,
		Monitored:        true,
		SeasonFolder:     true,
		MonitorOption:    "all",
	})
	if err != nil {
		t.Fatal(err)
	}
	ser3, err := seriesSvc.Add(ctx, library.AddSeriesRequest{
		TVDBID:           393189,
		QualityProfileID: qpRow.ID,
		RootFolderPath:   tvDir,
		SeriesType:       domain.SeriesTypeStandard,
		Monitored:        true,
		SeasonFolder:     true,
		MonitorOption:    "all",
	})
	if err != nil {
		t.Fatal(err)
	}

	seedEpisodeFile := func(ser *domain.Series, seasonNum, epNum int, qualJSON string, size int64, group string) domain.Episode {
		eps, err := seriesSvc.ListEpisodes(ctx, ser.ID, &seasonNum)
		if err != nil {
			t.Fatal(err)
		}
		var target domain.Episode
		found := false
		for _, ep := range eps {
			if ep.EpisodeNumber == epNum {
				target = ep
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("episode S%02dE%02d not found for %s", seasonNum, epNum, ser.Title)
		}
		relPath := fmt.Sprintf("Season %d/%s - S%02dE%02d.mkv", seasonNum, ser.Title, seasonNum, epNum)
		fullPath := filepath.Join(ser.Path, relPath)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte("smoke-episode-placeholder"), 0o640); err != nil {
			t.Fatal(err)
		}
		ef, err := wq.CreateEpisodeFile(ctx, sqlc.CreateEpisodeFileParams{
			SeriesID:      ser.ID,
			SeasonNumber:  int64(seasonNum),
			RelativePath:  relPath,
			Path:          fullPath,
			Size:          size,
			DateAdded:     now.Format(time.RFC3339),
			SceneName:     fmt.Sprintf("%s.S%02dE%02d.1080p.BluRay-%s", strings.ReplaceAll(ser.Title, " ", "."), seasonNum, epNum, group),
			ReleaseGroup:  group,
			QualityJson:   qualJSON,
			LanguagesJson: string(lBytes),
			MediaInfoJson: sql.NullString{String: string(miBytes), Valid: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := wq.SetEpisodeFileID(ctx, sqlc.SetEpisodeFileIDParams{
			EpisodeFileID: sql.NullInt64{Int64: ef.ID, Valid: true},
			ID:            target.ID,
		}); err != nil {
			t.Fatal(err)
		}
		return target
	}

	_ = seedEpisodeFile(ser1, 1, 1, string(qBytes), 4_200_000_000, "FraMeSToR")
	_ = seedEpisodeFile(ser1, 1, 2, string(qBytes), 3_950_000_000, "FraMeSToR")
	_ = seedEpisodeFile(ser1, 1, 3, string(qBytes), 4_100_000_000, "FraMeSToR")
	bbS2E1 := seedEpisodeFile(ser1, 2, 1, string(qHDBytes), 2_850_000_000, "DEMAND")
	_ = seedEpisodeFile(ser2, 2, 1, string(qBytes), 5_400_000_000, "FLUX")
	_ = seedEpisodeFile(ser3, 2, 1, string(qBytes), 4_900_000_000, "NTb")

	// Seed Indexers, Proxy, Download Client, Stats, and Movie + Series History
	idx1, err := wq.CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindTorznab),
		Name:                    "Prowlarr Torznab",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                20,
		SettingsJson:            `{"baseUrl":"http://prowlarr.local","apiPath":"/api","apiKey":"test-idx-key","categories":[2000,5000]}`,
		TagsJson:                "[]",
	})
	if err != nil {
		t.Fatal(err)
	}
	idx2, err := wq.CreateIndexer(ctx, sqlc.CreateIndexerParams{
		Kind:                    string(domain.IndexerKindNewznab),
		Name:                    "NZBgeek",
		Enabled:                 1,
		EnableRss:               1,
		EnableAutomaticSearch:   1,
		EnableInteractiveSearch: 1,
		Priority:                25,
		SettingsJson:            `{"baseUrl":"http://nzbgeek.local","apiPath":"/api","apiKey":"test-nzb-key","categories":[2000,5000]}`,
		TagsJson:                "[]",
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := wq.CreateIndexerProxy(ctx, sqlc.CreateIndexerProxyParams{
		Kind:         string(domain.IndexerProxyKindFlareSolverr),
		Name:         "FlareSolverr Local",
		SettingsJson: `{"host":"http://flaresolverr.local","port":8191,"requestTimeout":60}`,
		TagsJson:     "[]",
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := wq.CreateDownloadClient(ctx, sqlc.CreateDownloadClientParams{
		Kind:         string(domain.DownloadClientKindQBittorrent),
		Name:         "qBittorrent",
		Enabled:      1,
		Priority:     1,
		SettingsJson: `{"host":"127.0.0.1","port":8080}`,
		TagsJson:     "[]",
	}); err != nil {
		t.Fatal(err)
	}

	statEvents := []sqlc.CreateIndexerStatParams{
		{IndexerID: idx1.ID, EventType: "query", Query: "Breaking Bad", CategoriesJson: "[5000]", Successful: 1, ElapsedMs: 84, ResultCount: 6, Date: now.Add(-3 * time.Hour).Format(time.RFC3339)},
		{IndexerID: idx1.ID, EventType: "query", Query: "Inception", CategoriesJson: "[2000]", Successful: 1, ElapsedMs: 92, ResultCount: 4, Date: now.Add(-2 * time.Hour).Format(time.RFC3339)},
		{IndexerID: idx1.ID, EventType: "rss", CategoriesJson: "[2000,5000]", Successful: 1, ElapsedMs: 110, ResultCount: 25, Date: now.Add(-90 * time.Minute).Format(time.RFC3339)},
		{IndexerID: idx1.ID, EventType: "grab", Query: "Breaking.Bad.S02E01", CategoriesJson: "[5000]", Successful: 1, ElapsedMs: 65, ResultCount: 1, Date: now.Add(-45 * time.Minute).Format(time.RFC3339)},
		{IndexerID: idx2.ID, EventType: "query", Query: "Severance", CategoriesJson: "[5000]", Successful: 1, ElapsedMs: 128, ResultCount: 5, Date: now.Add(-2 * time.Hour).Format(time.RFC3339)},
		{IndexerID: idx2.ID, EventType: "query", Query: "Andor", CategoriesJson: "[5000]", Successful: 0, ElapsedMs: 410, ErrorMessage: "upstream timeout", Date: now.Add(-1 * time.Hour).Format(time.RFC3339)},
		{IndexerID: idx2.ID, EventType: "grab", Query: "Severance.S02E01", CategoriesJson: "[5000]", Successful: 1, ElapsedMs: 74, ResultCount: 1, Date: now.Add(-30 * time.Minute).Format(time.RFC3339)},
	}
	for _, ev := range statEvents {
		if _, err := wq.CreateIndexerStat(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := wq.CreateHistoryEvent(ctx, sqlc.CreateHistoryEventParams{
		MovieID:       sql.NullInt64{Int64: m1.ID, Valid: true},
		SourceTitle:   "Inception.2010.2160p.UHD.BluRay.REMUX.DV.HDR10.TrueHD.Atmos.7.1-FraMeSToR",
		QualityJson:   string(qBytes),
		LanguagesJson: string(lBytes),
		EventType:     string(domain.HistoryEventImported),
		DataJson:      `{"importedPath":"/movies/Inception (2010)/Inception (2010) [Bluray-2160p].mkv"}`,
		Date:          now.Add(-2 * time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wq.CreateSeriesHistory(ctx, sqlc.CreateSeriesHistoryParams{
		SeriesID:      sql.NullInt64{Int64: ser1.ID, Valid: true},
		EpisodeID:     sql.NullInt64{Int64: bbS2E1.ID, Valid: true},
		SourceTitle:   "Breaking.Bad.S02E01.1080p.BluRay.x264-DEMAND",
		QualityJson:   string(qHDBytes),
		LanguagesJson: string(lBytes),
		EventType:     string(domain.HistoryEventImported),
		DataJson:      `{"importedPath":"/tv/Breaking Bad/Season 2/Breaking Bad - S02E01.mkv"}`,
		Date:          now.Add(-45 * time.Minute).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	bus := scheduler.NewEventBus(scheduler.WithEventBusClock(nowFn))
	t.Cleanup(bus.Close)

	seeders1, peers1 := 142, 154
	seeders2, peers2 := 0, 2
	seedersTV1, peersTV1 := 98, 106
	seedersTV2, peersTV2 := 64, 71
	idxFactory := func(c domain.IndexerConfig) (indexer.Client, error) {
		proto := domain.ProtocolTorrent
		if c.Kind == domain.IndexerKindNewznab {
			proto = domain.ProtocolUsenet
		}
		return &smokeIndexer{
			cfg: c,
			movieReleases: []domain.ReleaseInfo{
				{
					GUID:        fmt.Sprintf("guid-%d-inception-remux", c.ID),
					Title:       "Inception.2010.2160p.UHD.BluRay.REMUX.HEVC.DV.TrueHD.7.1-FraMeSToR",
					Size:        52_400_000_000,
					DownloadURL: fmt.Sprintf("http://prowlarr.local/%d/dl/1", c.ID),
					IndexerID:   c.ID,
					Indexer:     c.Name,
					Protocol:    proto,
					TMDBID:      27205,
					PublishDate: now.Add(-6 * time.Hour),
					Languages:   []domain.Language{domain.LanguageEnglish},
					Seeders:     &seeders1,
					Peers:       &peers1,
				},
				{
					GUID:        fmt.Sprintf("guid-%d-inception-cam", c.ID),
					Title:       "Inception.2010.CAM.XviD-NOGRP",
					Size:        700_000_000,
					DownloadURL: fmt.Sprintf("http://prowlarr.local/%d/dl/2", c.ID),
					IndexerID:   c.ID,
					Indexer:     c.Name,
					Protocol:    proto,
					TMDBID:      27205,
					PublishDate: now.Add(-48 * time.Hour),
					Languages:   []domain.Language{domain.LanguageEnglish},
					Seeders:     &seeders2,
					Peers:       &peers2,
				},
			},
			tvReleases: []domain.ReleaseInfo{
				{
					GUID:        fmt.Sprintf("guid-%d-bb-s02-remux", c.ID),
					Title:       "Breaking.Bad.S02.2160p.UHD.BluRay.REMUX.HEVC.DV-FraMeSToR",
					Size:        38_200_000_000,
					DownloadURL: fmt.Sprintf("http://prowlarr.local/%d/dl/tv1", c.ID),
					IndexerID:   c.ID,
					Indexer:     c.Name,
					Protocol:    proto,
					PublishDate: now.Add(-4 * time.Hour),
					Languages:   []domain.Language{domain.LanguageEnglish},
					Seeders:     &seedersTV1,
					Peers:       &peersTV1,
				},
				{
					GUID:        fmt.Sprintf("guid-%d-bb-s02-1080p", c.ID),
					Title:       "Breaking.Bad.S02.1080p.BluRay.x264-DEMAND",
					Size:        14_600_000_000,
					DownloadURL: fmt.Sprintf("http://prowlarr.local/%d/dl/tv2", c.ID),
					IndexerID:   c.ID,
					Indexer:     c.Name,
					Protocol:    proto,
					PublishDate: now.Add(-12 * time.Hour),
					Languages:   []domain.Language{domain.LanguageEnglish},
					Seeders:     &seedersTV2,
					Peers:       &peersTV2,
				},
				{
					GUID:        fmt.Sprintf("guid-%d-bb-s02-hdtv", c.ID),
					Title:       "Breaking.Bad.S02E02.720p.HDTV.x264-NOGRP",
					Size:        1_100_000_000,
					DownloadURL: fmt.Sprintf("http://prowlarr.local/%d/dl/tv3", c.ID),
					IndexerID:   c.ID,
					Indexer:     c.Name,
					Protocol:    proto,
					PublishDate: now.Add(-36 * time.Hour),
					Languages:   []domain.Language{domain.LanguageEnglish},
					Seeders:     &seeders2,
					Peers:       &peers2,
				},
				{
					GUID:        fmt.Sprintf("guid-%d-severance-s02e02", c.ID),
					Title:       "Severance.S02E02.1080p.BluRay.x264-FLUX",
					Size:        4_800_000_000,
					DownloadURL: fmt.Sprintf("http://prowlarr.local/%d/dl/tv4", c.ID),
					IndexerID:   c.ID,
					Indexer:     c.Name,
					Protocol:    proto,
					PublishDate: now.Add(-3 * time.Hour),
					Languages:   []domain.Language{domain.LanguageEnglish},
					Seeders:     &seedersTV1,
					Peers:       &peersTV1,
				},
				{
					GUID:        fmt.Sprintf("guid-%d-andor-s02e02", c.ID),
					Title:       "Andor.S02E02.2160p.UHD.BluRay.x265-NTb",
					Size:        6_400_000_000,
					DownloadURL: fmt.Sprintf("http://prowlarr.local/%d/dl/tv5", c.ID),
					IndexerID:   c.ID,
					Indexer:     c.Name,
					Protocol:    proto,
					PublishDate: now.Add(-5 * time.Hour),
					Languages:   []domain.Language{domain.LanguageEnglish},
					Seeders:     &seedersTV2,
					Peers:       &peersTV2,
				},
			},
		}, nil
	}
	dlFactory := func(c domain.DownloadClientConfig) (download.Client, error) { return &smokeDL{cfg: c}, nil }
	notifyFactory := func(c domain.NotificationConfig) (notify.Notifier, error) { return &smokeNotifier{cfg: c}, nil }

	impCfg := importer.DefaultConfig()
	impCfg.ReadinessAge = time.Nanosecond
	imp := importer.New(st, smokeProber{}, builder, impCfg)

	svc, err := scheduler.NewService(scheduler.ServiceConfig{
		Store:                 st,
		Library:               libSvc,
		Metadata:              meta,
		Prober:                smokeProber{},
		Importer:              imp,
		EventBus:              bus,
		IndexerFactory:        idxFactory,
		DownloadClientFactory: dlFactory,
		NotifierFactory:       notifyFactory,
		AllowedDownloadDirs:   []string{downloadsDir},
		RootFolders:           []string{moviesDir},
		Clock:                 nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	runner := scheduler.NewCommandRunner(st, bus, scheduler.WithCommandClock(nowFn))
	runner.RegisterServiceHandlers(svc)

	cfg := config.Default()
	cfg.DataDir = tmpDir
	cfg.APIKey = "smoke-test-api-key-telecine-2026"
	redactor := config.NewRedactor(cfg.Secrets()...)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	statsRecorder := indexer.NewStoreStatsRecorder(st, indexer.WithStatsClock(nowFn), indexer.WithStatsRedactor(redactor))
	prowlarrClientFactory := func(c domain.IndexerConfig, _ *domain.IndexerProxyConfig) (indexer.Client, error) {
		return idxFactory(c)
	}
	indexerHub := indexer.NewHub(
		indexer.WithHubStats(statsRecorder),
		indexer.WithHubClock(nowFn),
		indexer.WithHubRedactor(redactor),
		indexer.WithHubClientFactory(prowlarrClientFactory),
	)

	subSvc := subtitle.NewService(st, nil, logger, nil)
	if err := subSvc.SeedDefaults(ctx); err != nil {
		t.Fatal(err)
	}
	// Seed 30 subtitle history and 30 subtitle blocklist entries to exercise /subtitles pagination.
	subBaseTS := nowFn().Add(-2 * time.Hour)
	for i := 1; i <= 30; i++ {
		ts := subBaseTS.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)
		if _, err := st.WriteQueries().CreateSubtitleHistory(ctx, sqlc.CreateSubtitleHistoryParams{
			MediaType: "movie", Action: "downloaded", Provider: "opensubtitlescom",
			Language: "en", Score: 92,
			SubtitlePath: fmt.Sprintf("/media/smoke-sub-%02d.en.srt", i),
			Description:  fmt.Sprintf("Smoke subtitle history #%02d", i),
			CreatedAt:    ts,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.WriteQueries().CreateSubtitleBlocklist(ctx, sqlc.CreateSubtitleBlocklistParams{
			MediaType: "movie", Provider: "opensubtitlescom",
			ProviderSubID: fmt.Sprintf("smoke-bl-%02d", i), Language: "en", CreatedAt: ts,
		}); err != nil {
			t.Fatal(err)
		}
	}

	apiSrv, err := v3.NewServer(v3.ServerConfig{
		Config:                &cfg,
		Store:                 st,
		Library:               libSvc,
		Metadata:              meta,
		Importer:              imp,
		Service:               svc,
		Subtitles:             subSvc,
		CommandRunner:         runner,
		EventBus:              bus,
		Organizer:             builder,
		Prober:                smokeProber{},
		Redactor:              redactor,
		Logger:                logger,
		UIHandler:             webui.Handler(),
		Version:               "0.1.0-smoke",
		SSEKeepaliveInterval:  100 * time.Millisecond,
		Now:                   nowFn,
		IndexerFactory:        idxFactory,
		DownloadClientFactory: dlFactory,
		NotifierFactory:       notifyFactory,
	})
	if err != nil {
		t.Fatal(err)
	}

	sonarrSrv, err := sonarr.NewServer(sonarr.ServerConfig{
		Config:                &cfg,
		URLBase:               "/sonarr",
		APIKeyFunc:            apiSrv.CurrentAPIKey,
		SessionValidator:      apiSrv.ValidateBrowserSession,
		Store:                 st,
		Series:                seriesSvc,
		TVMetadata:            tvMeta,
		Importer:              imp,
		Prober:                smokeProber{},
		StatsRecorder:         statsRecorder,
		Redactor:              redactor,
		Logger:                logger,
		Version:               "0.1.0-smoke",
		Now:                   nowFn,
		IndexerFactory:        idxFactory,
		DownloadClientFactory: dlFactory,
		NotifierFactory:       notifyFactory,
	})
	if err != nil {
		t.Fatal(err)
	}

	prowlarrSrv, err := prowlarr.NewServer(prowlarr.ServerConfig{
		Store:                 st,
		APIKeyFunc:            apiSrv.CurrentAPIKey,
		SessionValidator:      apiSrv.ValidateBrowserSession,
		URLBase:               "/prowlarr",
		Version:               "0.1.0-smoke",
		Logger:                logger,
		Redactor:              redactor,
		Now:                   nowFn,
		Hub:                   indexerHub,
		StatsRecorder:         statsRecorder,
		IndexerClientFactory:  prowlarrClientFactory,
		DownloadClientFactory: dlFactory,
	})
	if err != nil {
		t.Fatal(err)
	}

	rootMux := http.NewServeMux()
	rootMux.Handle("/sonarr/", sonarrSrv)
	rootMux.Handle("/sonarr", sonarrSrv)
	rootMux.Handle("/prowlarr/", prowlarrSrv)
	rootMux.Handle("/prowlarr", prowlarrSrv)
	rootMux.HandleFunc("GET /smoke-art/", serveSmokeArt)
	rootMux.Handle("/", apiSrv.Handler())

	httpSrv := httptest.NewServer(rootMux)
	defer httpSrv.Close()

	// Sanity check unified /ping, /sonarr/ping, and /prowlarr/ping
	for _, pingPath := range []string{"/ping", "/sonarr/ping", "/prowlarr/ping"} {
		resp, err := http.Get(httpSrv.URL + pingPath)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: err=%v resp=%v", pingPath, err, resp)
		}
		_ = resp.Body.Close()
	}

	smokeScript := filepath.Join("..", "..", "web", "scripts", "smoke-test.mjs")
	cmd := exec.Command("node", smokeScript)
	cmd.Env = append(os.Environ(),
		"TELECINE_URL="+httpSrv.URL,
		"TELECINE_API_KEY="+cfg.APIKey,
		"SCREENSHOT_DIR=/tmp/telecine-ui-screenshots",
	)
	out, err := cmd.CombinedOutput()
	t.Logf("smoke-test.mjs output:\n%s", string(out))
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("smoke-test.mjs failed (exit %d): %v", exitErr.ExitCode(), err)
		}
		t.Fatalf("smoke-test.mjs failed: %v", err)
	}
	fmt.Println("Headless Chrome smoke test completed with screenshots in /tmp/telecine-ui-screenshots")
}

func ptrTime(t time.Time) *time.Time {
	return &t
}
