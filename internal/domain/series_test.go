package domain_test

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestDomainPackagePurity(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read domain dir: %v", err)
	}

	allowed := map[string]bool{
		"encoding/json": true,
		"errors":        true,
		"fmt":           true,
		"maps":          true,
		"slices":        true,
		"strconv":       true,
		"strings":       true,
		"time":          true,
		"unicode":       true,
	}

	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Clean(name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range file.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if !allowed[path] {
				t.Fatalf("domain file %s imports non-pure package %q (must stay zero-I/O, zero-DB, zero-HTTP)", name, path)
			}
		}
	}
}

func TestSeriesAndMediaEnums(t *testing.T) {
	for _, st := range []domain.SeriesType{domain.SeriesTypeStandard, domain.SeriesTypeDaily, domain.SeriesTypeAnime} {
		if !st.Valid() {
			t.Fatalf("expected SeriesType %q to be valid", st)
		}
	}
	for _, bad := range []domain.SeriesType{"", "sitcom"} {
		if bad.Valid() {
			t.Fatalf("expected SeriesType %q to be invalid", bad)
		}
	}

	for _, ss := range []domain.SeriesStatus{domain.SeriesStatusContinuing, domain.SeriesStatusEnded, domain.SeriesStatusUpcoming, domain.SeriesStatusDeleted} {
		if !ss.Valid() {
			t.Fatalf("expected SeriesStatus %q to be valid", ss)
		}
	}
	for _, bad := range []domain.SeriesStatus{"", "cancelled"} {
		if bad.Valid() {
			t.Fatalf("expected SeriesStatus %q to be invalid", bad)
		}
	}

	for _, mt := range []domain.MediaType{domain.MediaTypeMovie, domain.MediaTypeSeries} {
		if !mt.Valid() {
			t.Fatalf("expected MediaType %q to be valid", mt)
		}
	}
	for _, bad := range []domain.MediaType{"", "music"} {
		if bad.Valid() {
			t.Fatalf("expected MediaType %q to be invalid", bad)
		}
	}

	for _, ms := range []domain.MultiEpisodeStyle{
		domain.MultiEpisodeStyleExtend,
		domain.MultiEpisodeStyleDuplicate,
		domain.MultiEpisodeStyleRepeat,
		domain.MultiEpisodeStyleScene,
		domain.MultiEpisodeStyleRange,
		domain.MultiEpisodeStylePrefixedRange,
	} {
		if !ms.Valid() {
			t.Fatalf("expected MultiEpisodeStyle %q to be valid", ms)
		}
	}
	if domain.MultiEpisodeStyle("invalid").Valid() {
		t.Fatalf("expected invalid MultiEpisodeStyle")
	}

	for _, cr := range []domain.ColonReplacementStyle{
		domain.ColonReplacementStyleDelete,
		domain.ColonReplacementStyleDash,
		domain.ColonReplacementStyleSpaceDash,
		domain.ColonReplacementStyleSpaceDashSpace,
		domain.ColonReplacementStyleSmart,
		domain.ColonReplacementStyleCustom,
	} {
		if !cr.Valid() {
			t.Fatalf("expected ColonReplacementStyle %q to be valid", cr)
		}
	}
	if domain.ColonReplacementStyle("keep").Valid() {
		t.Fatalf("expected invalid ColonReplacementStyle")
	}
}

func TestEpisodeHasFileAndSeriesJSONRoundTrip(t *testing.T) {
	var zeroFileID int64
	posFileID := int64(42)

	epNoFile := domain.Episode{ID: 1}
	epZeroFile := domain.Episode{ID: 2, EpisodeFileID: &zeroFileID}
	epWithFile := domain.Episode{ID: 3, EpisodeFileID: &posFileID}

	if epNoFile.HasFile() || epZeroFile.HasFile() {
		t.Fatalf("expected HasFile false when EpisodeFileID is nil or 0")
	}
	if !epWithFile.HasFile() {
		t.Fatalf("expected HasFile true when EpisodeFileID is positive")
	}

	now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	absNum := 14
	dailyPart := 1
	series := domain.Series{
		ID:                10,
		TVDBID:            81189,
		TMDBID:            1396,
		IMDbID:            "tt0903747",
		TVMazeID:          169,
		Title:             "Breaking Bad",
		TitleSlug:         "breaking-bad",
		Year:              2008,
		Status:            domain.SeriesStatusEnded,
		SeriesType:        domain.SeriesTypeStandard,
		Monitored:         true,
		SeasonFolder:      true,
		UseSceneNumbering: false,
		Path:              "/tv/Breaking Bad",
		RootFolderPath:    "/tv",
		QualityProfileID:  1,
		OriginalLanguage:  domain.LanguageEnglish,
		Genres:            []string{"Drama", "Crime"},
		Tags:              []int64{1, 2},
		FirstAired:        &now,
		AddedAt:           now,
		Seasons:           []domain.Season{{ID: 1, SeriesID: 10, SeasonNumber: 1, Monitored: true}},
		AlternateTitles:   []domain.SeriesAltTitle{{ID: 1, SeriesID: 10, Title: "BrBa", CleanTitle: "brba"}},
	}

	raw, err := json.Marshal(series)
	if err != nil {
		t.Fatalf("marshal Series: %v", err)
	}
	var gotSeries domain.Series
	if err := json.Unmarshal(raw, &gotSeries); err != nil {
		t.Fatalf("unmarshal Series: %v", err)
	}
	if gotSeries.TVDBID != 81189 || gotSeries.TitleSlug != "breaking-bad" || len(gotSeries.Seasons) != 1 || len(gotSeries.AlternateTitles) != 1 {
		t.Fatalf("Series JSON round-trip mismatch: %+v", gotSeries)
	}

	parsed := domain.ParsedEpisodeInfo{
		SeriesTitle:            "Breaking Bad",
		SeriesTitleClean:       "breakingbad",
		ReleaseTitle:           "Breaking.Bad.S01E01.1080p.BluRay.x264-GRP",
		SimpleReleaseTitle:     "Breaking Bad S01E01",
		SeasonNumber:           1,
		EpisodeNumbers:         []int{1},
		AbsoluteEpisodeNumbers: []int{absNum},
		Quality:                domain.NewQualityModel(domain.QualityBluray1080p, domain.NewRevision()),
		Languages:              []domain.Language{domain.LanguageEnglish},
		ReleaseGroup:           "GRP",
		DailyPart:              &dailyPart,
	}
	pRaw, err := json.Marshal(parsed)
	if err != nil {
		t.Fatalf("marshal ParsedEpisodeInfo: %v", err)
	}
	var gotParsed domain.ParsedEpisodeInfo
	if err := json.Unmarshal(pRaw, &gotParsed); err != nil {
		t.Fatalf("unmarshal ParsedEpisodeInfo: %v", err)
	}
	if gotParsed.SeasonNumber != 1 || len(gotParsed.EpisodeNumbers) != 1 || gotParsed.DailyPart == nil || *gotParsed.DailyPart != 1 {
		t.Fatalf("ParsedEpisodeInfo JSON round-trip mismatch: %+v", gotParsed)
	}

	naming := domain.DefaultTVNamingConfig()
	if !naming.ColonReplacementFormat.Valid() || !naming.MultiEpisodeStyle.Valid() {
		t.Fatalf("DefaultTVNamingConfig produced invalid enum values: %+v", naming)
	}
	if naming.StandardEpisodeFormat == "" || naming.SeriesFolderFormat == "" || naming.SeasonFolderFormat == "" || naming.SpecialsFolderFormat == "" {
		t.Fatalf("DefaultTVNamingConfig has empty default format strings: %+v", naming)
	}
}

func TestProwlarrModelsAndValidation(t *testing.T) {
	for _, k := range []domain.IndexerProxyKind{domain.IndexerProxyKindHTTP, domain.IndexerProxyKindSOCKS5, domain.IndexerProxyKindFlareSolverr} {
		if !k.Valid() {
			t.Fatalf("expected IndexerProxyKind %q to be valid", k)
		}
	}
	if domain.IndexerProxyKind("tor").Valid() {
		t.Fatalf("expected unknown IndexerProxyKind to be invalid")
	}

	for _, et := range []domain.IndexerStatEventType{
		domain.IndexerStatEventQuery,
		domain.IndexerStatEventRSS,
		domain.IndexerStatEventGrab,
		domain.IndexerStatEventAuth,
		domain.IndexerStatEventFailed,
	} {
		if !et.Valid() {
			t.Fatalf("expected IndexerStatEventType %q to be valid", et)
		}
	}
	if domain.IndexerStatEventType("unknown").Valid() {
		t.Fatalf("expected unknown IndexerStatEventType to be invalid")
	}

	validProxy := domain.IndexerProxyConfig{
		ID:             1,
		Kind:           domain.IndexerProxyKindFlareSolverr,
		Name:           "FlareSolverr",
		Host:           "http://flaresolverr",
		Port:           8191,
		RequestTimeout: 60,
		Tags:           []int64{3},
	}
	if err := validProxy.Validate(); err != nil {
		t.Fatalf("expected valid IndexerProxyConfig, got %v", err)
	}

	invalidProxies := []domain.IndexerProxyConfig{
		{Kind: "bogus", Name: "bad", Host: "localhost", Port: 8080},
		{Kind: domain.IndexerProxyKindHTTP, Name: "  ", Host: "localhost", Port: 8080},
		{Kind: domain.IndexerProxyKindHTTP, Name: "nohost", Host: "", Port: 8080},
		{Kind: domain.IndexerProxyKindHTTP, Name: "badport0", Host: "localhost", Port: 0},
		{Kind: domain.IndexerProxyKindSOCKS5, Name: "badport65536", Host: "localhost", Port: 65536},
		{Kind: domain.IndexerProxyKindFlareSolverr, Name: "negtimeout", Host: "localhost", Port: 8191, RequestTimeout: -1},
	}
	for _, p := range invalidProxies {
		if err := p.Validate(); err == nil {
			t.Fatalf("expected validation error for proxy %+v", p)
		}
	}

	now := time.Date(2026, 12, 9, 21, 0, 0, 0, time.UTC)
	ev := domain.IndexerStatEvent{
		ID:          7,
		IndexerID:   2,
		EventType:   domain.IndexerStatEventQuery,
		Query:       "Severance",
		Categories:  []int{5000, 5040},
		Successful:  true,
		ElapsedMS:   145,
		ResultCount: 12,
		Date:        now,
	}
	evRaw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal IndexerStatEvent: %v", err)
	}
	var gotEv domain.IndexerStatEvent
	if err := json.Unmarshal(evRaw, &gotEv); err != nil {
		t.Fatalf("unmarshal IndexerStatEvent: %v", err)
	}
	if gotEv.EventType != domain.IndexerStatEventQuery || gotEv.ElapsedMS != 145 || len(gotEv.Categories) != 2 {
		t.Fatalf("IndexerStatEvent round-trip mismatch: %+v", gotEv)
	}

	summary := domain.IndexerStatsSummary{
		IndexerID:                2,
		IndexerName:              "NZBgeek",
		NumberOfQueries:          10,
		NumberOfGrabs:            3,
		NumberOfRssQueries:       24,
		NumberOfFailedQueries:    1,
		NumberOfFailedGrabs:      0,
		NumberOfFailedRssQueries: 2,
		AverageResponseTimeMS:    210.5,
	}
	sRaw, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal IndexerStatsSummary: %v", err)
	}
	var gotSummary domain.IndexerStatsSummary
	if err := json.Unmarshal(sRaw, &gotSummary); err != nil {
		t.Fatalf("unmarshal IndexerStatsSummary: %v", err)
	}
	if gotSummary != summary {
		t.Fatalf("IndexerStatsSummary round-trip mismatch: got %+v, want %+v", gotSummary, summary)
	}
}
