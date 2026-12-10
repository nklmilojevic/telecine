package organizer_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/organizer"
)

func TestCleanTitleParity(t *testing.T) {
	cases := []struct {
		title string
		want  string
	}{
		{"Florence + the Machine", "Florence + the Machine"},
		{"Beyoncé X10", "Beyonce X10"},
		{"Girlfriends' Guide to Divorce", "Girlfriends Guide to Divorce"},
		{"Rule #23: Never Lie to the Kids", "Rule #23 Never Lie to the Kids"},
		{"Anne Hathaway/Florence + The Machine", "Anne Hathaway Florence + The Machine"},
		{"Chris Rock/Prince", "Chris Rock Prince"},
		{"Karma's a B*tch!", "Karmas a B-tch!"},
		{"Ke$ha: My Crazy Beautiful Life", "Ke$ha My Crazy Beautiful Life"},
		{"$#*! My Dad Says", "$#-! My Dad Says"},
		{"Free! - Iwatobi Swim Club", "Free! Iwatobi Swim Club"},
		{"Tamara Ecclestone: Billion $$ Girl", "Tamara Ecclestone Billion $$ Girl"},
		{"Marvel's Agents of S.H.I.E.L.D.", "Marvels Agents of S.H.I.E.L.D"},
		{"Castle (2009)", "Castle 2009"},
		{"Law & Order (UK)", "Law and Order UK"},
		{"Is this okay?", "Is this okay"},
		{"[a] title", "a title"},
		{`backslash \ backlash`, "backslash backlash"},
		{"I'm the Boss", "Im the Boss"},
		{"Won`t Get Fooled Again", "Wont Get Fooled Again"},
		{"Don’t Blink", "Dont Blink"},
		{"The ` Legend of Kings", "The Legend of Kings"},
		{"Joker: Folie à deux", "Joker Folie a deux"},
	}

	cfg := organizer.DefaultNamingConfig()
	cfg.RenameMovies = true
	cfg.StandardMovieFormat = "{Movie CleanTitle}"
	b := organizer.NewBuilder(cfg)

	for _, tc := range cases {
		got := b.BuildFileName(domain.Movie{Title: tc.title}, domain.MovieFile{Quality: domain.NewQualityModel(domain.QualityHDTV720p, domain.NewRevision())}, nil)
		if got != tc.want {
			t.Errorf("CleanTitle(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

func TestTitleTheAndCleanTitleThe(t *testing.T) {
	cases := []struct {
		title        string
		wantThe      string
		wantCleanThe string
	}{
		{"The Mist", "Mist, The", "Mist, The"},
		{"A Place to Call Home", "Place to Call Home, A", "Place to Call Home, A"},
		{"An Adventure in Space and Time", "Adventure in Space and Time, An", "Adventure in Space and Time, An"},
		{"The Flash (2010)", "Flash, The (2010)", "Flash, The 2010"},
		{"The Rat Pack (A&E)", "Rat Pack, The (A&E)", "Rat Pack, The AandE"},
		{"The Climax: I (Almost) Got Away With It (2016)", "Climax - I (Almost) Got Away With It, The (2016)", "Climax I Almost Got Away With It, The 2016"},
		{"The Astonishing Jæg (Latin America)", "Astonishing Jæg, The (Latin America)", "Astonishing Jaeg, The Latin America"},
		{"A", "A", "A"},
		{"3%", "3%", "3%"},
	}

	cfgThe := organizer.DefaultNamingConfig()
	cfgThe.RenameMovies = true
	cfgThe.StandardMovieFormat = "{Movie TitleThe}"
	bThe := organizer.NewBuilder(cfgThe)

	cfgClean := organizer.DefaultNamingConfig()
	cfgClean.RenameMovies = true
	cfgClean.StandardMovieFormat = "{Movie CleanTitleThe}"
	bClean := organizer.NewBuilder(cfgClean)

	mf := domain.MovieFile{Quality: domain.NewQualityModel(domain.QualityHDTV720p, domain.NewRevision())}
	for _, tc := range cases {
		if got := bThe.BuildFileName(domain.Movie{Title: tc.title}, mf, nil); got != tc.wantThe {
			t.Errorf("{Movie TitleThe}(%q) = %q, want %q", tc.title, got, tc.wantThe)
		}
		if got := bClean.BuildFileName(domain.Movie{Title: tc.title}, mf, nil); got != tc.wantCleanThe {
			t.Errorf("{Movie CleanTitleThe}(%q) = %q, want %q", tc.title, got, tc.wantCleanThe)
		}
	}
}

func TestColonReplacementModesAndCustom(t *testing.T) {
	cases := []struct {
		title   string
		format  organizer.ColonReplacementFormat
		custom  string
		replace bool
		want    string
	}{
		{"CSI: Vegas", organizer.ColonReplacementSmart, "", true, "CSI - Vegas"},
		{"CSI: Vegas", organizer.ColonReplacementDash, "", true, "CSI- Vegas"},
		{"CSI: Vegas", organizer.ColonReplacementDelete, "", true, "CSI Vegas"},
		{"CSI: Vegas", organizer.ColonReplacementSpaceDash, "", true, "CSI - Vegas"},
		{"CSI: Vegas", organizer.ColonReplacementSpaceDashSpace, "", true, "CSI - Vegas"},
		{"CSI: Vegas", organizer.ColonReplacementCustom, " _ ", true, "CSI _ Vegas"},
		{"CSI: Vegas", organizer.ColonReplacementCustom, " ~", true, "CSI ~ Vegas"},
		{"Movie:Title", organizer.ColonReplacementSmart, "", true, "Movie-Title"},
		{"Movie:Title", organizer.ColonReplacementDash, "", true, "Movie-Title"},
		{"Movie:Title", organizer.ColonReplacementDelete, "", true, "MovieTitle"},
		{"Movie:Title", organizer.ColonReplacementSpaceDash, "", true, "Movie -Title"},
		{"Movie:Title", organizer.ColonReplacementSpaceDashSpace, "", true, "Movie - Title"},
		{"Movie:Title", organizer.ColonReplacementCustom, "__", true, "Movie_Title"},
		{"Movie:Title", organizer.ColonReplacementCustom, " - ", true, "Movie - Title"},
		{"Movie:Title", organizer.ColonReplacementSmart, "", false, "MovieTitle"},
	}

	mf := domain.MovieFile{Quality: domain.NewQualityModel(domain.QualityHDTV720p, domain.NewRevision())}
	for _, tc := range cases {
		cfg := organizer.DefaultNamingConfig()
		cfg.RenameMovies = true
		cfg.ReplaceIllegalCharacters = tc.replace
		cfg.ColonReplacementFormat = tc.format
		cfg.CustomColonReplacementFormat = tc.custom
		cfg.StandardMovieFormat = "{Movie Title}"

		b := organizer.NewBuilder(cfg)
		got := b.BuildFileName(domain.Movie{Title: tc.title}, mf, nil)
		if got != tc.want {
			t.Errorf("colon mode %v custom=%q replace=%v (%q) = %q, want %q",
				tc.format, tc.custom, tc.replace, tc.title, got, tc.want)
		}
	}
}

func TestIllegalCharactersAndPathTraversalAndReservedNames(t *testing.T) {
	t.Run("illegal characters replaced vs stripped", func(t *testing.T) {
		raw := `A\B/C<D>E?F*G|H"I`
		wantReplaced := "A+B+CDE!F-GHI"
		if got := organizer.CleanFileName(raw); got != wantReplaced {
			t.Errorf("CleanFileName(%q) = %q, want %q", raw, got, wantReplaced)
		}

		cfg := organizer.DefaultNamingConfig()
		cfg.ReplaceIllegalCharacters = false
		wantStripped := "ABCDEFGHI"
		if got := organizer.CleanFileNameWithConfig(raw, cfg); got != wantStripped {
			t.Errorf("CleanFileNameWithConfig(replace=false, %q) = %q, want %q", raw, got, wantStripped)
		}
	})

	t.Run("path traversal prevented in titles and formats", func(t *testing.T) {
		cfg := organizer.DefaultNamingConfig()
		cfg.RenameMovies = true
		cfg.StandardMovieFormat = "../{Movie Title}/../../{Quality Title}"
		b := organizer.NewBuilder(cfg)

		m := domain.Movie{Title: "../../etc/passwd", Path: "/movies/Safe"}
		mf := domain.MovieFile{Quality: domain.NewQualityModel(domain.QualityBluray1080p, domain.NewRevision())}

		name := b.BuildFileName(m, mf, nil)
		if strings.Contains(name, "..") {
			t.Fatalf("BuildFileName produced traversal component: %q", name)
		}
		if name != filepath.Join("+.+etc+passwd", "Bluray-1080p") {
			t.Errorf("BuildFileName = %q, want %q", name, filepath.Join("+.+etc+passwd", "Bluray-1080p"))
		}

		cfgFolder := organizer.DefaultNamingConfig()
		cfgFolder.MovieFolderFormat = "../{Movie Title}"
		bf := organizer.NewBuilder(cfgFolder)
		folder := bf.BuildFolderName(domain.Movie{Title: ".."})
		if folder != "" {
			t.Errorf("BuildFolderName('..') = %q, want empty", folder)
		}
	})

	t.Run("reserved windows device names rewritten", func(t *testing.T) {
		cfg := organizer.DefaultNamingConfig()
		cfg.RenameMovies = true
		cfg.StandardMovieFormat = "{Movie.Title} ({Release Year})"
		cfg.MovieFolderFormat = "{Movie.Title} ({Release Year})"
		b := organizer.NewBuilder(cfg)
		mf := domain.MovieFile{Quality: domain.NewQualityModel(domain.QualityHDTV720p, domain.NewRevision())}

		cases := []struct {
			title string
			year  int
			want  string
		}{
			{"Con Game", 2021, "Con_Game (2021)"},
			{"Com1 Sat", 2021, "Com1_Sat (2021)"},
			{"aux.box", 2020, "aux_box (2020)"},
			{"lpt9.test", 2022, "lpt9_test (2022)"},
			{"nul.file", 2023, "nul_file (2023)"},
			{"prn.doc", 2024, "prn_doc (2024)"},
		}
		for _, tc := range cases {
			m := domain.Movie{Title: tc.title, Year: tc.year}
			if got := b.BuildFileName(m, mf, nil); got != tc.want {
				t.Errorf("BuildFileName(%q) = %q, want %q", tc.title, got, tc.want)
			}
			if got := b.BuildFolderName(m); got != tc.want {
				t.Errorf("BuildFolderName(%q) = %q, want %q", tc.title, got, tc.want)
			}
		}
	})
}

func TestCustomFormatsAndEditionAndIDTags(t *testing.T) {
	cfs := []domain.CustomFormat{
		{Name: "INTERNAL", IncludeCustomFormatWhenRenaming: true},
		{Name: "AMZN", IncludeCustomFormatWhenRenaming: true},
		{Name: "NAME WITH SPACES", IncludeCustomFormatWhenRenaming: true},
		{Name: "NotIncludedFormat", IncludeCustomFormatWhenRenaming: false},
	}
	m := domain.Movie{Title: "Movie Title", Year: 2023, IMDbID: "tt12345", TMDBID: 123456}
	mf := domain.MovieFile{
		Quality:      domain.NewQualityModel(domain.QualityHDTV720p, domain.NewRevision()),
		ReleaseGroup: "RadarrTest",
		Edition:      "imax 10th anniversary edition",
	}

	cases := []struct {
		format string
		want   string
	}{
		{"{Custom Formats}", "INTERNAL AMZN NAME WITH SPACES"},
		{"{Custom Formats:-INTERNAL,NAME WITH SPACES}", "AMZN"},
		{"{Custom Formats:INTERNAL,NAME WITH SPACES}", "INTERNAL NAME WITH SPACES"},
		{"{Custom Formats:-}", "{Custom Formats:-}"},
		{"{Custom Format:AMZN}", "AMZN"},
		{"{Custom Format:DOESNOTEXIST}", ""},
		{"{Movie Title} {{edition-{Edition Tags}}}", "Movie Title {{edition-IMAX 10th Anniversary Edition}}"},
		{"{Movie Title} {imdb-{ImdbId}} {{tmdb-{TmdbId}}}", "Movie Title {imdb-tt12345} {{tmdb-123456}}"},
	}

	for _, tc := range cases {
		cfg := organizer.DefaultNamingConfig()
		cfg.RenameMovies = true
		cfg.StandardMovieFormat = tc.format
		b := organizer.NewBuilder(cfg)

		got := b.BuildFileName(m, mf, cfs)
		if got != tc.want {
			t.Errorf("format %q = %q, want %q", tc.format, got, tc.want)
		}
	}
}

func TestMediaInfoHDRAtmosChannelsAndLanguages(t *testing.T) {
	m := domain.Movie{Title: "Dune", Year: 2021}
	mf := domain.MovieFile{
		Quality:   domain.NewQualityModel(domain.QualityRemux2160p, domain.NewRevision()),
		SceneName: "Dune.2021.2160p.UHD.BluRay.REMUX.DV.HDR10.HEVC.TrueHD.Atmos.7.1-GROUP",
		MediaInfo: &domain.MediaInfo{
			VideoFormat:    "hevc",
			VideoBitDepth:  10,
			VideoHDRFormat: domain.HDRFormatDolbyVisionHDR10,
			AudioStreams: []domain.AudioStream{
				{
					Format:           "truehd",
					CodecID:          "thd+",
					Profile:          "Dolby TrueHD + Dolby Atmos",
					Channels:         8,
					ChannelPositions: "7.1 (Object Based)",
					Language:         "eng",
					IsAtmos:          true,
				},
				{
					Format:   "ac3",
					Channels: 6,
					Language: "fre",
				},
			},
			SubtitleStreams: []domain.SubtitleStream{
				{Language: "eng"},
				{Language: "ger"},
				{Language: "nob"},
			},
		},
	}

	cfg := organizer.DefaultNamingConfig()
	cfg.RenameMovies = true
	cfg.StandardMovieFormat = "{Movie Title} ({Release Year}) [{Quality Full}] [{MediaInfo VideoDynamicRange}] [{MediaInfo VideoDynamicRangeType}] [{MediaInfo VideoCodec} {MediaInfo VideoBitDepth}bit] [{MediaInfo AudioCodec} {MediaInfo AudioChannels}] {MediaInfo AudioLanguages} {MediaInfo SubtitleLanguages}"
	b := organizer.NewBuilder(cfg)

	want := "Dune (2021) [Remux-2160p] [HDR] [DV HDR10] [HEVC 10bit] [TrueHD Atmos 7.1] [EN+FR] [EN+DE+NB]"
	if got := b.BuildFileName(m, mf, nil); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}

	// Verify flat MediaInfo fields fallback when AudioStreams/SubtitleStreams are empty.
	mfFlat := domain.MovieFile{
		Quality: domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision()),
		MediaInfo: &domain.MediaInfo{
			VideoFormat:    "av1",
			VideoBitDepth:  10,
			VideoHDRFormat: domain.HDRFormatHDR10Plus,
			AudioCodec:     "eac3",
			AudioChannels:  6,
			AudioAtmos:     true,
			AudioLanguages: []string{"eng", "jpn"},
			Subtitles:      []string{"eng"},
		},
	}
	cfg.StandardMovieFormat = "{MediaInfo VideoDynamicRangeType} {MediaInfo VideoCodec} {MediaInfo AudioCodec} {MediaInfo AudioChannels} {MediaInfo AudioLanguages} {MediaInfo SubtitleLanguages}"
	b = organizer.NewBuilder(cfg)
	wantFlat := "HDR10Plus AV1 EAC3 Atmos 6.0 [EN+JA] [EN]"
	if got := b.BuildFileName(m, mfFlat, nil); got != wantFlat {
		t.Errorf("flat fallback got %q, want %q", got, wantFlat)
	}
}

func TestTokenAndFilenameByteLengthTruncation(t *testing.T) {
	t.Run("token truncation positive and negative", func(t *testing.T) {
		m := domain.Movie{Title: "The Fantastic Life of Mr. Sisko", Year: 2024}

		cases := []struct {
			format string
			want   string
		}{
			{"{Movie Title:16}", "The Fantastic..."},
			{"{Movie TitleThe:17}", "Fantastic Life..."},
			{"{Movie CleanTitle:-13}", "...Mr. Sisko"},
		}
		for _, tc := range cases {
			cfg := organizer.DefaultNamingConfig()
			cfg.MovieFolderFormat = tc.format
			b := organizer.NewBuilder(cfg)
			if got := b.BuildFolderName(m); got != tc.want {
				t.Errorf("BuildFolderName(%q) = %q, want %q", tc.format, got, tc.want)
			}
		}
	})

	t.Run("release group truncation under 255", func(t *testing.T) {
		cfg := organizer.DefaultNamingConfig()
		cfg.RenameMovies = true
		cfg.StandardMovieFormat = "{Movie Title} ({Release Year}) {Quality Full}-{ReleaseGroup:12}"
		b := organizer.NewBuilder(cfg)

		m := domain.Movie{Title: "The Fantastic Life of Mr. Sisko", Year: 2024}
		mf := domain.MovieFile{
			Quality:      domain.NewQualityModel(domain.QualityBluray1080p, domain.NewRevision()),
			ReleaseGroup: "IWishIWasALittleBitTallerIWishIWasABallerIWishIHadAGirlWhoLookedGood",
		}
		want := "The Fantastic Life of Mr. Sisko (2024) Bluray-1080p-IWishIWas..."
		got := b.BuildFileName(m, mf, nil)
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		if len(got) > organizer.MaxFileNameBytes {
			t.Errorf("len(got) = %d > %d", len(got), organizer.MaxFileNameBytes)
		}
	})

	t.Run("255 byte component limit with multi-byte UTF-8 and extension", func(t *testing.T) {
		cfg := organizer.DefaultNamingConfig()
		cfg.RenameMovies = true
		cfg.StandardMovieFormat = "{Movie Title}"
		b := organizer.NewBuilder(cfg)

		// 100 3-byte runes = 300 UTF-8 bytes
		longTitle := strings.Repeat("語", 100)
		m := domain.Movie{Title: longTitle, Path: "/movies/long"}
		mf := domain.MovieFile{Quality: domain.NewQualityModel(domain.QualityBluray1080p, domain.NewRevision())}

		fileName := b.BuildFileName(m, mf, nil)
		if len(fileName) > organizer.MaxFileNameBytes {
			t.Fatalf("BuildFileName byte length %d exceeds %d", len(fileName), organizer.MaxFileNameBytes)
		}

		fullPath := b.BuildFilePath(m, mf, "mkv", nil)
		base := filepath.Base(fullPath)
		if len(base) > organizer.MaxFileNameBytes {
			t.Fatalf("BuildFilePath base byte length %d exceeds %d", len(base), organizer.MaxFileNameBytes)
		}
		if !strings.HasSuffix(base, ".mkv") {
			t.Errorf("expected .mkv suffix, got %q", base)
		}
	})

	t.Run("MovieTitleFirstCharacter", func(t *testing.T) {
		cfg := organizer.DefaultNamingConfig()
		cfg.MovieFolderFormat = "{Movie TitleFirstCharacter}/{Movie Title}"
		b := organizer.NewBuilder(cfg)

		cases := []struct {
			title string
			want  string
		}{
			{"The Mist", filepath.Join("M", "The Mist")},
			{"The '80s Greatest", filepath.Join("8", "The '80s Greatest")},
			{"¡Mucha Lucha!", filepath.Join("M", "¡Mucha Lucha!")},
			{".hack", filepath.Join("H", "hack")},
			{"Ütopya", filepath.Join("U", "Ütopya")},
			{"Æon Flux", filepath.Join("A", "Æon Flux")},
		}
		for _, tc := range cases {
			if got := b.BuildFolderName(domain.Movie{Title: tc.title}); got != tc.want {
				t.Errorf("BuildFolderName(%q) = %q, want %q", tc.title, got, tc.want)
			}
		}
	})
}

func TestTVBuilder_ComponentByteLimitsAndUnsafeSegmentFiltering(t *testing.T) {
	// 100 3-byte runes = 300 UTF-8 bytes (> 255 byte filesystem component limit).
	longTitle := strings.Repeat("語", 100)

	t.Run("BuildFileName and BuildFilePath truncate non-episode-title components and drop empty/unsafe segments", func(t *testing.T) {
		cfg := domain.DefaultTVNamingConfig()
		cfg.RenameEpisodes = true
		cfg.StandardEpisodeFormat = "../{ImdbId}/./{Series Title} - S{season:00}E{episode:00}"

		b := organizer.NewTVBuilder(cfg)
		series := domain.Series{
			Title:        longTitle,
			Path:         "/tv/long-series",
			SeasonFolder: true,
		}
		eps := []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 2, Title: "Pilot"}}
		ef := domain.EpisodeFile{Quality: domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision())}

		name := b.BuildFileName(eps, series, ef, ".mkv", nil)
		if strings.Contains(name, "..") || strings.HasPrefix(name, string(filepath.Separator)) {
			t.Fatalf("unsafe or leading-separator filename: %q", name)
		}
		if len(name) > organizer.MaxFileNameBytes {
			t.Fatalf("BuildFileName byte length %d exceeds %d: %q", len(name), organizer.MaxFileNameBytes, name)
		}
		if !strings.HasSuffix(name, ".mkv") {
			t.Fatalf("expected .mkv suffix, got %q", name)
		}
		if !strings.Contains(name, "S01E02") {
			t.Fatalf("expected episode identifier S01E02 to survive series title shortening, got %q", name)
		}

		fullPath := b.BuildFilePath(eps, series, ef, "mkv", nil)
		base := filepath.Base(fullPath)
		if len(base) > organizer.MaxFileNameBytes {
			t.Fatalf("BuildFilePath base byte length %d exceeds %d", len(base), organizer.MaxFileNameBytes)
		}
		if !strings.HasSuffix(base, ".mkv") {
			t.Fatalf("expected .mkv suffix on full path base, got %q", base)
		}
		if !strings.Contains(base, "S01E02") {
			t.Fatalf("expected S01E02 in BuildFilePath base, got %q", base)
		}

		eps3 := []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 3, Title: "Episode Three"}}
		fullPath3 := b.BuildFilePath(eps3, series, ef, "mkv", nil)
		if !strings.Contains(filepath.Base(fullPath3), "S01E03") {
			t.Fatalf("expected S01E03 in second episode path, got %q", fullPath3)
		}
		if fullPath3 == fullPath {
			t.Fatalf("expected distinct paths for E02 and E03, both produced %q", fullPath)
		}
	})

	t.Run("reserves extension space on last surviving component when trailing pattern is empty", func(t *testing.T) {
		cfg := domain.DefaultTVNamingConfig()
		cfg.RenameEpisodes = true
		cfg.StandardEpisodeFormat = "{Series Title}/{ImdbId}"

		b := organizer.NewTVBuilder(cfg)
		series := domain.Series{
			Title:        longTitle,
			IMDbID:       "",
			Path:         "/tv/long-series",
			SeasonFolder: false,
		}
		eps := []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot"}}
		ef := domain.EpisodeFile{Quality: domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision())}

		name := b.BuildFileName(eps, series, ef, ".mkv", nil)
		if len(name) > organizer.MaxFileNameBytes {
			t.Fatalf("BuildFileName byte length %d exceeds %d: %q", len(name), organizer.MaxFileNameBytes, name)
		}
		if !strings.HasSuffix(name, ".mkv") {
			t.Fatalf("expected .mkv suffix, got %q", name)
		}
		if strings.Contains(name, string(filepath.Separator)) {
			t.Fatalf("expected empty trailing token dropped with single basename component, got %q", name)
		}

		fullPath := b.BuildFilePath(eps, series, ef, "mkv", nil)
		base := filepath.Base(fullPath)
		if len(base) > organizer.MaxFileNameBytes {
			t.Fatalf("BuildFilePath base byte length %d exceeds %d: %q", len(base), organizer.MaxFileNameBytes, base)
		}
		if !strings.HasSuffix(base, ".mkv") {
			t.Fatalf("expected .mkv suffix on fullPath base, got %q", base)
		}
	})

	t.Run("does not reset exhausted path budget and enforces budget across nested patterns", func(t *testing.T) {
		cfg := domain.DefaultTVNamingConfig()
		cfg.RenameEpisodes = true
		cfg.StandardEpisodeFormat = "{Series Title} - S{season:00}E{episode:00}"

		series := domain.Series{
			Title:        "Show",
			Path:         "/tv/show",
			SeasonFolder: true,
		}
		eps := []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 2, Title: "Pilot"}}
		ef := domain.EpisodeFile{Quality: domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision())}

		seasonPath := organizer.NewTVBuilder(cfg).BuildSeasonPath(series, 1) // "/tv/show/Season 01"

		// Exact exhaustion: only enough bytes left for "/" + ".mkv" (0 bytes for basename).
		exactBudget := len(seasonPath) + 1 + len(".mkv")
		bExact := organizer.NewTVBuilder(cfg, organizer.TVOptions{MaxFilePathBytes: exactBudget})
		if got := bExact.BuildFilePath(eps, series, ef, ".mkv", nil); got != "" {
			t.Fatalf("expected empty failure path on exact exhaustion (budget=%d), got %q", exactBudget, got)
		}

		// Over-exhaustion: seasonPath already exceeds MaxFilePathBytes.
		overBudget := len(seasonPath) - 2
		bOver := organizer.NewTVBuilder(cfg, organizer.TVOptions{MaxFilePathBytes: overBudget})
		if got := bOver.BuildFilePath(eps, series, ef, ".mkv", nil); got != "" {
			t.Fatalf("expected empty failure path when seasonPath exceeds budget (budget=%d), got %q", overBudget, got)
		}

		// Nested pattern must share remainingPathLength across all retained segments and separators.
		nestedCfg := domain.DefaultTVNamingConfig()
		nestedCfg.RenameEpisodes = true
		nestedCfg.StandardEpisodeFormat = "SubFolder/{Series Title} - S{season:00}E{episode:00}"

		nestedSeries := domain.Series{
			Title:        strings.Repeat("A", 80),
			Path:         "/tv/s",
			SeasonFolder: false,
		}
		const maxNestedPath = 48
		bNested := organizer.NewTVBuilder(nestedCfg, organizer.TVOptions{MaxFilePathBytes: maxNestedPath})
		nestedPath := bNested.BuildFilePath(eps, nestedSeries, ef, ".mkv", nil)
		if nestedPath == "" {
			t.Fatalf("expected non-empty nested path within %d bytes", maxNestedPath)
		}
		if len(nestedPath) > maxNestedPath {
			t.Fatalf("nested path length %d exceeds MaxFilePathBytes %d: %q", len(nestedPath), maxNestedPath, nestedPath)
		}
		if !strings.Contains(filepath.Base(nestedPath), "S01E02") || !strings.HasSuffix(nestedPath, ".mkv") {
			t.Fatalf("expected S01E02 and .mkv preserved in nested path, got %q", nestedPath)
		}

		// Nested pattern where two long segments would each fit in remainingPathLength individually
		// must share the budget across all retained segments and separators.
		doubleLongCfg := domain.DefaultTVNamingConfig()
		doubleLongCfg.RenameEpisodes = true
		doubleLongCfg.StandardEpisodeFormat = "{Series Title}/{Series Title} - S{season:00}E{episode:00}"
		const doubleLongMax = 120
		bDoubleLong := organizer.NewTVBuilder(doubleLongCfg, organizer.TVOptions{MaxFilePathBytes: doubleLongMax})
		doubleLongPath := bDoubleLong.BuildFilePath(eps, nestedSeries, ef, ".mkv", nil)
		if doubleLongPath == "" {
			t.Fatalf("expected non-empty double-long nested path within %d bytes", doubleLongMax)
		}
		if len(doubleLongPath) > doubleLongMax {
			t.Fatalf("double-long nested path length %d exceeds MaxFilePathBytes %d: %q", len(doubleLongPath), doubleLongMax, doubleLongPath)
		}
		if !strings.Contains(filepath.Base(doubleLongPath), "S01E02") || !strings.HasSuffix(doubleLongPath, ".mkv") {
			t.Fatalf("expected S01E02 and .mkv preserved in double-long nested path, got %q", doubleLongPath)
		}

		// Nested pattern where directory + separator + ext leaves 0 bytes for basename must fail.
		nestedExactBudget := len(nestedSeries.Path) + 1 + len("SubFolder") + 1 + len(".mkv")
		bNestedExact := organizer.NewTVBuilder(nestedCfg, organizer.TVOptions{MaxFilePathBytes: nestedExactBudget})
		if got := bNestedExact.BuildFilePath(eps, nestedSeries, ef, ".mkv", nil); got != "" {
			t.Fatalf("expected empty failure path when nested budget %d leaves no room for basename, got %q", nestedExactBudget, got)
		}
	})

	t.Run("GetSeriesFolder splits segments, drops traversal/empty segments, and enforces 255-byte limit", func(t *testing.T) {
		cfg := domain.DefaultTVNamingConfig()
		cfg.SeriesFolderFormat = "../{ImdbId}/./{Series TitleFirstCharacter}/{Series Title}"

		b := organizer.NewTVBuilder(cfg)
		folder := b.GetSeriesFolder(domain.Series{Title: longTitle})
		segs := strings.Split(folder, string(filepath.Separator))
		if len(segs) != 2 {
			t.Fatalf("expected 2 safe segments, got %d (%q)", len(segs), folder)
		}
		for _, seg := range segs {
			if seg == "" || seg == "." || seg == ".." {
				t.Fatalf("unexpected unsafe segment %q in %q", seg, folder)
			}
			if len(seg) > organizer.MaxFileNameBytes {
				t.Fatalf("segment length %d exceeds %d: %q", len(seg), organizer.MaxFileNameBytes, seg)
			}
		}
	})

	t.Run("GetSeasonFolder and BuildSeasonPath split segments, drop traversal/empty segments, and enforce 255-byte limit", func(t *testing.T) {
		cfg := domain.DefaultTVNamingConfig()
		cfg.SeasonFolderFormat = "../{ImdbId}/./{Season Title}/Season {season:00}"

		b := organizer.NewTVBuilder(cfg, organizer.TVOptions{
			SeasonTitles: map[int]string{1: longTitle},
		})
		series := domain.Series{
			Title:        "Test Show",
			Path:         "/tv/Test Show",
			SeasonFolder: true,
		}
		seasonFolder := b.GetSeasonFolder(series, 1)
		segs := strings.Split(seasonFolder, string(filepath.Separator))
		if len(segs) != 2 {
			t.Fatalf("expected 2 safe season folder segments, got %d (%q)", len(segs), seasonFolder)
		}
		if len(segs[0]) > organizer.MaxFileNameBytes {
			t.Fatalf("season title segment length %d exceeds %d", len(segs[0]), organizer.MaxFileNameBytes)
		}
		if segs[1] != "Season 01" {
			t.Fatalf("second segment = %q, want %q", segs[1], "Season 01")
		}

		seasonPath := b.BuildSeasonPath(series, 1)
		if !strings.HasPrefix(seasonPath, filepath.Clean(series.Path)+string(filepath.Separator)) {
			t.Fatalf("seasonPath escaped series.Path: %q", seasonPath)
		}
		if !strings.HasSuffix(seasonPath, filepath.Join(segs[0], "Season 01")) {
			t.Fatalf("unexpected seasonPath: %q", seasonPath)
		}
	})

	t.Run("does not truncate original filename when RenameEpisodes is disabled", func(t *testing.T) {
		cfg := domain.DefaultTVNamingConfig()
		cfg.RenameEpisodes = false

		series := domain.Series{
			Title:        "Show",
			Path:         "/tv/show",
			SeasonFolder: true,
		}
		eps := []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 2, Title: "Pilot"}}
		ef2 := domain.EpisodeFile{
			SceneName: "Show.Name.S01E02.1080p.WEB-DL",
			Quality:   domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision()),
		}
		ef3 := domain.EpisodeFile{
			SceneName: "Show.Name.S01E03.1080p.WEB-DL",
			Quality:   domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision()),
		}

		seasonPath := organizer.NewTVBuilder(cfg).BuildSeasonPath(series, 1) // "/tv/show/Season 01"
		exactBudget := len(seasonPath) + 1 + len(ef2.SceneName) + len(".mkv")

		// Exact budget preserves original filename intact.
		bExact := organizer.NewTVBuilder(cfg, organizer.TVOptions{MaxFilePathBytes: exactBudget})
		gotExact := bExact.BuildFilePath(eps, series, ef2, ".mkv", nil)
		wantExact := filepath.Join(seasonPath, ef2.SceneName+".mkv")
		if gotExact != wantExact {
			t.Fatalf("exact budget path = %q, want %q", gotExact, wantExact)
		}

		// One byte short must fail rather than silently truncating/colliding distinct episodes.
		bShort := organizer.NewTVBuilder(cfg, organizer.TVOptions{MaxFilePathBytes: exactBudget - 1})
		if got := bShort.BuildFilePath(eps, series, ef2, ".mkv", nil); got != "" {
			t.Fatalf("expected empty path when over path budget with RenameEpisodes=false, got %q", got)
		}
		if got := bShort.BuildFilePath([]domain.Episode{{SeasonNumber: 1, EpisodeNumber: 3}}, series, ef3, ".mkv", nil); got != "" {
			t.Fatalf("expected empty path for second over-budget episode with RenameEpisodes=false, got %q", got)
		}

		// Exceeding MaxFileNameBytes must also reject rather than truncate.
		bSmallName := organizer.NewTVBuilder(cfg, organizer.TVOptions{MaxFileNameBytes: len(ef2.SceneName) + len(".mkv") - 1})
		if got := bSmallName.BuildFilePath(eps, series, ef2, ".mkv", nil); got != "" {
			t.Fatalf("expected empty path when exceeding MaxFileNameBytes with RenameEpisodes=false, got %q", got)
		}
	})

	t.Run("reserves space for fixed basename before shortening a shrinkable directory", func(t *testing.T) {
		cfg := domain.DefaultTVNamingConfig()
		cfg.RenameEpisodes = true
		cfg.StandardEpisodeFormat = "{Series Title}/S{season:00}E{episode:00}"

		series := domain.Series{
			Title:        strings.Repeat("A", 120),
			Path:         "/tv/s",
			SeasonFolder: false,
		}
		eps2 := []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 2, Title: "Pilot"}}
		eps3 := []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 3, Title: "Episode Three"}}
		ef := domain.EpisodeFile{Quality: domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision())}

		// Leave exactly 40 bytes after "/tv/s/" for "{Series Title}/S01E02.mkv".
		// 29-byte title + "/" (1) + "S01E02" (6) + ".mkv" (4) = 40 bytes.
		budget40 := len(series.Path) + 1 + 40
		b := organizer.NewTVBuilder(cfg, organizer.TVOptions{MaxFilePathBytes: budget40})

		got2 := b.BuildFilePath(eps2, series, ef, ".mkv", nil)
		wantSuffix := string(filepath.Separator) + "S01E02.mkv"
		if got2 == "" {
			t.Fatalf("expected valid path when 40 bytes are available to nested pattern, got empty")
		}
		if len(got2) > budget40 {
			t.Fatalf("path length %d exceeds budget %d: %q", len(got2), budget40, got2)
		}
		if !strings.HasSuffix(got2, wantSuffix) {
			t.Fatalf("expected path ending in %q, got %q", wantSuffix, got2)
		}
		wantExact := filepath.Join(series.Path, strings.Repeat("A", 29), "S01E02.mkv")
		if got2 != wantExact {
			t.Fatalf("got %q, want %q", got2, wantExact)
		}

		got3 := b.BuildFilePath(eps3, series, ef, ".mkv", nil)
		if !strings.HasSuffix(got3, string(filepath.Separator)+"S01E03.mkv") || got3 == got2 {
			t.Fatalf("expected distinct path ending in /S01E03.mkv, got %q", got3)
		}

		// Multi-byte UTF-8 long series title also fits cleanly within 40 bytes.
		utf8Series := series
		utf8Series.Title = longTitle
		gotUTF8 := b.BuildFilePath(eps2, utf8Series, ef, ".mkv", nil)
		if gotUTF8 == "" || len(gotUTF8) > budget40 || !strings.HasSuffix(gotUTF8, wantSuffix) {
			t.Fatalf("expected valid UTF-8 nested path <= %d bytes ending in %q, got %q (len=%d)", budget40, wantSuffix, gotUTF8, len(gotUTF8))
		}

		// When fewer bytes remain than 1-byte dir + "/S01E02.mkv" (12 bytes), fail cleanly.
		tooSmall := len(series.Path) + 1 + 11
		bTooSmall := organizer.NewTVBuilder(cfg, organizer.TVOptions{MaxFilePathBytes: tooSmall})
		if got := bTooSmall.BuildFilePath(eps2, series, ef, ".mkv", nil); got != "" {
			t.Fatalf("expected empty path when budget cannot fit directory and basename, got %q", got)
		}
	})

	t.Run("preserves episode identifiers with episode title token and rejects when identifier cannot fit", func(t *testing.T) {
		cfg := domain.DefaultTVNamingConfig()
		cfg.RenameEpisodes = true
		cfg.StandardEpisodeFormat = "{Series Title} - S{season:00}E{episode:00} - {Episode Title}"

		series := domain.Series{
			Title:        longTitle,
			Path:         "/tv/s",
			SeasonFolder: false,
		}
		eps2 := []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 2, Title: "Pilot"}}
		eps3 := []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 3, Title: "Episode Three"}}
		ef := domain.EpisodeFile{Quality: domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision())}

		// Tight budget leaving 12 bytes for filename: "S01E02.mkv" (10 bytes) fits cleanly
		// without a leading separator or overflowing ellipsis.
		tightBudget := len(series.Path) + 1 + 12
		bTight := organizer.NewTVBuilder(cfg, organizer.TVOptions{MaxFilePathBytes: tightBudget})
		got2 := bTight.BuildFilePath(eps2, series, ef, ".mkv", nil)
		got3 := bTight.BuildFilePath(eps3, series, ef, ".mkv", nil)
		if filepath.Base(got2) != "S01E02.mkv" {
			t.Fatalf("expected S01E02.mkv under tight budget, got %q", got2)
		}
		if filepath.Base(got3) != "S01E03.mkv" {
			t.Fatalf("expected S01E03.mkv under tight budget, got %q", got3)
		}

		// Budget smaller than "S01E02.mkv" must fail rather than truncating off the episode number.
		tooTight := len(series.Path) + 1 + len("S01E02.mkv") - 1
		bTooTight := organizer.NewTVBuilder(cfg, organizer.TVOptions{MaxFilePathBytes: tooTight})
		if got := bTooTight.BuildFilePath(eps2, series, ef, ".mkv", nil); got != "" {
			t.Fatalf("expected empty path when S01E02.mkv cannot fit, got %q", got)
		}
	})

	t.Run("keeps known-good episode title when sanitization shortens it below input length", func(t *testing.T) {
		cfg := domain.DefaultTVNamingConfig()
		cfg.RenameEpisodes = true
		cfg.ColonReplacementFormat = domain.ColonReplacementStyleDelete
		cfg.StandardEpisodeFormat = "S{season:00}E{episode:00}/{Episode Title}"

		series := domain.Series{
			Title:        "Show",
			Path:         "/tv/s",
			SeasonFolder: false,
		}
		eps := []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 2, Title: "A:B"}}
		ef := domain.EpisodeFile{Quality: domain.NewQualityModel(domain.QualityWEBDL1080p, domain.NewRevision())}

		b := organizer.NewTVBuilder(cfg, organizer.TVOptions{})
		got := b.BuildFilePath(eps, series, ef, ".mkv", nil)
		want := filepath.Join(series.Path, "S01E02", "AB.mkv")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}

		// Also verify tight path budget with a shrinkable directory before {Episode Title}:
		// minSegmentLength must reserve the 3-byte input budget needed to render "A:B" -> "AB",
		// not the 2-byte sanitized output length, so the final pass succeeds.
		cfgShrink := cfg
		cfgShrink.StandardEpisodeFormat = "{Series Title}/{Episode Title}"
		longShow := series
		longShow.Title = strings.Repeat("X", 80)
		// 40 bytes after "/tv/s/": 32-byte dir + "/" (1) + "AB" (2, needing 3-byte input budget) + ".mkv" (4) = 39 <= 40.
		budget40 := len(longShow.Path) + 1 + 40
		bTight := organizer.NewTVBuilder(cfgShrink, organizer.TVOptions{MaxFilePathBytes: budget40})
		gotTight := bTight.BuildFilePath(eps, longShow, ef, ".mkv", nil)
		wantTight := filepath.Join(longShow.Path, strings.Repeat("X", 32), "AB.mkv")
		if gotTight != wantTight {
			t.Fatalf("tight budget: got %q, want %q", gotTight, wantTight)
		}
	})
}
