package customformat_test

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/domain"
)

func wrapSpec(s domain.CustomFormatSpec) domain.CustomFormatSpecification {
	return domain.CustomFormatSpecification{Spec: s}
}

func TestEvaluateAllSpecTypes(t *testing.T) {
	eval := customformat.NewEvaluator()

	baseInput := customformat.Input{
		SimpleReleaseTitle: "Dune.Part.Two.2024.IMAX.2160p.UHD.BluRay.Remux.HEVC.TrueHD.7.1.Atmos-FraMeSToR",
		Filename:           "Dune Part Two (2024) IMAX [Remux-2160p].mkv",
		ReleaseGroup:       "FraMeSToR",
		Edition:            "IMAX",
		Quality: domain.NewQualityModel(domain.QualityRemux2160p, domain.Revision{
			Version: 1,
		}),
		Languages:        []domain.Language{domain.LanguageEnglish, domain.LanguageFrench},
		OriginalLanguage: domain.LanguageEnglish,
		IndexerFlags:     domain.IndexerFlagGFreeleech | domain.IndexerFlagGInternal,
		Size:             65 * 1024 * 1024 * 1024, // 65 GiB
		Year:             2024,
	}

	tests := []struct {
		name  string
		spec  domain.CustomFormatSpec
		input customformat.Input
		want  bool
	}{
		{
			name:  "ReleaseTitle matches SimpleReleaseTitle case-insensitively",
			spec:  domain.ReleaseTitleSpecification{Pattern: `\btruehd\b.*\batmos\b`},
			input: baseInput,
			want:  true,
		},
		{
			name: "ReleaseTitle falls back to Filename when SimpleReleaseTitle misses",
			spec: domain.ReleaseTitleSpecification{Pattern: `\[Remux-2160p\]`},
			input: customformat.Input{
				SimpleReleaseTitle: "Dune.Part.Two.2024",
				Filename:           "Dune Part Two (2024) [Remux-2160p].mkv",
			},
			want: true,
		},
		{
			name:  "ReleaseTitle supports .NET lookbehinds and lookaheads",
			spec:  domain.ReleaseTitleSpecification{Pattern: `(?<=2160p\.)UHD(?=\.BluRay)`},
			input: baseInput,
			want:  true,
		},
		{
			name: "ReleaseTitle empty target returns false even for negative lookahead",
			spec: domain.ReleaseTitleSpecification{Pattern: `^(?!.*Remux).*$`},
			input: customformat.Input{
				SimpleReleaseTitle: "Movie.2024.Remux",
				Filename:           "",
			},
			want: false,
		},
		{
			name:  "ReleaseGroup matches exact group case-insensitively",
			spec:  domain.ReleaseGroupSpecification{Pattern: `^framestor$`},
			input: baseInput,
			want:  true,
		},
		{
			name:  "ReleaseGroup missing returns false even for negated-content lookahead",
			spec:  domain.ReleaseGroupSpecification{Pattern: `^(?!.*YIFY).*$`},
			input: customformat.Input{},
			want:  false,
		},
		{
			name:  "ReleaseGroup missing with .+ negated returns true",
			spec:  domain.ReleaseGroupSpecification{Pattern: `.+`, Negate: true},
			input: customformat.Input{},
			want:  true,
		},
		{
			name:  "Edition matches",
			spec:  domain.EditionSpecification{Pattern: `\bimax\b`},
			input: baseInput,
			want:  true,
		},
		{
			name:  "Edition missing returns false",
			spec:  domain.EditionSpecification{Pattern: `.*`},
			input: customformat.Input{},
			want:  false,
		},
		{
			name:  "Source matches bluray",
			spec:  domain.SourceSpecification{Source: domain.QualitySourceBluray},
			input: baseInput,
			want:  true,
		},
		{
			name:  "Source zero quality resolves to unknown",
			spec:  domain.SourceSpecification{Source: domain.QualitySourceUnknown},
			input: customformat.Input{},
			want:  true,
		},
		{
			name:  "Resolution matches 2160",
			spec:  domain.ResolutionSpecification{Resolution: 2160},
			input: baseInput,
			want:  true,
		},
		{
			name:  "Resolution mismatch",
			spec:  domain.ResolutionSpecification{Resolution: 1080},
			input: baseInput,
			want:  false,
		},
		{
			name:  "QualityModifier matches remux",
			spec:  domain.QualityModifierSpecification{Modifier: domain.QualityModifierRemux},
			input: baseInput,
			want:  true,
		},
		{
			name:  "QualityModifier zero quality resolves to none",
			spec:  domain.QualityModifierSpecification{Modifier: domain.QualityModifierNone},
			input: customformat.Input{},
			want:  true,
		},
		{
			name:  "Language matches present language",
			spec:  domain.LanguageSpecification{LanguageID: domain.LanguageFrench.ID},
			input: baseInput,
			want:  true,
		},
		{
			name:  "Language OriginalLanguage resolves against movie OriginalLanguage",
			spec:  domain.NewOriginalLanguageSpecification("Original", false, false, false),
			input: baseInput,
			want:  true,
		},
		{
			name: "Language OriginalLanguage does not match when OriginalLanguage is Unknown",
			spec: domain.NewOriginalLanguageSpecification("Original", false, false, false),
			input: customformat.Input{
				Languages:        []domain.Language{domain.LanguageEnglish},
				OriginalLanguage: domain.LanguageUnknown,
			},
			want: false,
		},
		{
			name: "Language OriginalLanguage with ExceptLanguage and Negate",
			spec: domain.NewOriginalLanguageSpecification("Only Original", true, true, false),
			input: customformat.Input{
				Languages:        []domain.Language{domain.LanguageJapanese},
				OriginalLanguage: domain.LanguageJapanese,
			},
			want: true,
		},
		{
			name: "Language empty languages with Negate returns true",
			spec: domain.LanguageSpecification{LanguageID: domain.LanguageEnglish.ID, Negate: true},
			input: customformat.Input{
				Languages: nil,
			},
			want: true,
		},
		{
			name:  "IndexerFlag matches bitmask",
			spec:  domain.IndexerFlagSpecification{Flag: domain.IndexerFlagGInternal},
			input: baseInput,
			want:  true,
		},
		{
			name:  "IndexerFlag requires all bits in spec flag",
			spec:  domain.IndexerFlagSpecification{Flag: domain.IndexerFlagGFreeleech | domain.IndexerFlagPTPGolden},
			input: baseInput,
			want:  false,
		},
		{
			name:  "Size matches strictly greater than min and at most max",
			spec:  domain.SizeSpecification{Min: 60, Max: 65},
			input: baseInput,
			want:  true,
		},
		{
			name:  "Size equal to min is excluded (exclusive lower bound)",
			spec:  domain.SizeSpecification{Min: 65, Max: 100},
			input: baseInput,
			want:  false,
		},
		{
			name: "Size fractional GiB",
			spec: domain.SizeSpecification{Min: 1.5, Max: 2.5},
			input: customformat.Input{
				Size: 2 * 1024 * 1024 * 1024,
			},
			want: true,
		},
		{
			name: "Size huge max does not overflow int64",
			spec: domain.SizeSpecification{Min: 1, Max: 1e12},
			input: customformat.Input{
				Size: 10 * 1024 * 1024 * 1024,
			},
			want: true,
		},
		{
			name:  "Year inclusive lower bound",
			spec:  domain.YearSpecification{Min: 2024, Max: 2026},
			input: baseInput,
			want:  true,
		},
		{
			name:  "Year inclusive upper bound",
			spec:  domain.YearSpecification{Min: 2000, Max: 2024},
			input: baseInput,
			want:  true,
		},
		{
			name:  "Year out of range",
			spec:  domain.YearSpecification{Min: 2020, Max: 2023},
			input: baseInput,
			want:  false,
		},
		{
			name:  "Pointer spec value also works",
			spec:  &domain.YearSpecification{Min: 2024, Max: 2024},
			input: baseInput,
			want:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := eval.EvaluateSpec(tc.spec, tc.input)
			if err != nil {
				t.Fatalf("EvaluateSpec error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMatchesGroupSemantics(t *testing.T) {
	eval := customformat.NewEvaluator()
	input := customformat.Input{
		SimpleReleaseTitle: "Movie.2024.1080p.BluRay.x265-GROUP",
		Quality:            domain.NewQualityModel(domain.QualityBluray1080p, domain.NewRevision()),
	}

	tests := []struct {
		name  string
		specs []domain.CustomFormatSpecification
		want  bool
	}{
		{
			name:  "empty specs never match",
			specs: nil,
			want:  false,
		},
		{
			name: "non-required specs in same group OR together",
			specs: []domain.CustomFormatSpecification{
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "HEVC", Required: false}),
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "x265", Required: false}),
			},
			want: true,
		},
		{
			name: "required specs in same group AND together",
			specs: []domain.CustomFormatSpecification{
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "x265", Required: true}),
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "HDR", Required: true}),
			},
			want: false,
		},
		{
			name: "mixed required and non-required in same group requires required AND at least one non-required",
			specs: []domain.CustomFormatSpecification{
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "x265", Required: true}),
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "10bit", Required: false}),
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "HDR", Required: false}),
			},
			want: false,
		},
		{
			name: "mixed required and non-required matches when required and one non-required match",
			specs: []domain.CustomFormatSpecification{
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "x265", Required: true}),
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "BluRay", Required: false}),
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "HDR", Required: false}),
			},
			want: true,
		},
		{
			name: "different spec types AND across groups",
			specs: []domain.CustomFormatSpecification{
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "x265"}),
				wrapSpec(domain.ResolutionSpecification{Resolution: 720}),
				wrapSpec(domain.ResolutionSpecification{Resolution: 1080}),
			},
			want: true,
		},
		{
			name: "fails when one spec group fails",
			specs: []domain.CustomFormatSpecification{
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "x265"}),
				wrapSpec(domain.ResolutionSpecification{Resolution: 2160}),
			},
			want: false,
		},
		{
			name: "negate + required",
			specs: []domain.CustomFormatSpecification{
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: "Remux", Negate: true, Required: true}),
				wrapSpec(domain.SourceSpecification{Source: domain.QualitySourceBluray}),
			},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cf := domain.CustomFormat{
				ID:             1,
				Name:           tc.name,
				Specifications: tc.specs,
			}
			got, err := eval.Matches(cf, input)
			if err != nil {
				t.Fatalf("Matches error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEvaluateErrors(t *testing.T) {
	eval := customformat.NewEvaluator()
	var nilPtr *domain.ReleaseTitleSpecification

	if _, err := eval.EvaluateSpec(nil, customformat.Input{}); err == nil {
		t.Fatal("expected error for nil spec")
	}
	if _, err := eval.EvaluateSpec(nilPtr, customformat.Input{}); err == nil {
		t.Fatal("expected error for nil pointer spec")
	}
	if _, err := eval.EvaluateSpec(domain.ReleaseTitleSpecification{Pattern: ""}, customformat.Input{}); err == nil {
		t.Fatal("expected error for empty regex pattern")
	}
	if _, err := eval.EvaluateSpec(domain.ReleaseTitleSpecification{Pattern: "["}, customformat.Input{}); err == nil {
		t.Fatal("expected error for invalid regex pattern")
	}
	if _, err := eval.Matches(domain.CustomFormat{
		Name:           "broken",
		Specifications: []domain.CustomFormatSpecification{{Spec: nil}},
	}, customformat.Input{}); err == nil {
		t.Fatal("expected error for nil wrapped spec")
	}
}

func TestInputConstructors(t *testing.T) {
	movie := domain.Movie{
		Title:            "The Matrix",
		Year:             1999,
		OriginalLanguage: domain.LanguageEnglish,
	}

	t.Run("NewInputFromRelease uses parsed fields and falls back cleanly", func(t *testing.T) {
		parsed := domain.ParsedMovieInfo{
			ReleaseTitle: "The.Matrix.1999.1080p.BluRay.x264-GROUP",
			Quality:      domain.NewQualityModel(domain.QualityBluray1080p, domain.NewRevision()),
			ReleaseGroup: "GROUP",
			Edition:      "Remastered",
		}
		release := domain.ReleaseInfo{
			Title:        "The.Matrix.1999.1080p.BluRay.x264-GROUP",
			Size:         12 * 1024 * 1024 * 1024,
			Languages:    []domain.Language{domain.LanguageEnglish},
			IndexerFlags: domain.IndexerFlagGFreeleech,
		}

		in := customformat.NewInputFromRelease(movie, parsed, release)
		if in.SimpleReleaseTitle != parsed.ReleaseTitle {
			t.Fatalf("SimpleReleaseTitle = %q, want %q", in.SimpleReleaseTitle, parsed.ReleaseTitle)
		}
		if in.Year != 1999 {
			t.Fatalf("Year = %d, want 1999", in.Year)
		}
		if len(in.Languages) != 1 || in.Languages[0] != domain.LanguageEnglish {
			t.Fatalf("Languages = %+v, want [English]", in.Languages)
		}
		if in.IndexerFlags != domain.IndexerFlagGFreeleech || in.Size != release.Size {
			t.Fatalf("unexpected flags/size: %+v", in)
		}
	})

	t.Run("NewInputFromMovieFile prioritizes SceneName, simplifies invalid chars, and avoids dot basename on empty path", func(t *testing.T) {
		file := domain.MovieFile{
			SceneName:    "The.Matrix.<1999>.1080p.BluRay-GROUP",
			RelativePath: "",
			Size:         10 * 1024 * 1024 * 1024,
			Quality:      domain.NewQualityModel(domain.QualityBluray1080p, domain.NewRevision()),
			Languages:    []domain.Language{domain.LanguageEnglish},
			ReleaseGroup: "GROUP",
			Edition:      "Remastered",
			IndexerFlags: domain.IndexerFlagGInternal,
		}
		in := customformat.NewInputFromMovieFile(movie, file)
		if in.SimpleReleaseTitle != "The.Matrix.1999.1080p.BluRay-GROUP" {
			t.Fatalf("SimpleReleaseTitle = %q", in.SimpleReleaseTitle)
		}
		if in.Filename != "" {
			t.Fatalf("Filename = %q, want empty string", in.Filename)
		}

		file2 := domain.MovieFile{
			OriginalFilePath: `C:\Downloads\The.Matrix.1999.mkv`,
			RelativePath:     "The Matrix (1999)/The Matrix (1999) Bluray-1080p.mkv",
		}
		in2 := customformat.NewInputFromMovieFile(movie, file2)
		if in2.SimpleReleaseTitle != "The.Matrix.1999.mkv" {
			t.Fatalf("SimpleReleaseTitle = %q, want The.Matrix.1999.mkv", in2.SimpleReleaseTitle)
		}
		if in2.Filename != "The Matrix (1999) Bluray-1080p.mkv" {
			t.Fatalf("Filename = %q", in2.Filename)
		}
	})
}

func TestCalculateScoreAndRenamingTRaSHGuides(t *testing.T) {
	remuxTier01 := domain.CustomFormat{
		ID:                              1,
		Name:                            "Remux Tier 01",
		IncludeCustomFormatWhenRenaming: false,
		Specifications: []domain.CustomFormatSpecification{
			wrapSpec(domain.SourceSpecification{Source: domain.QualitySourceBluray}),
			wrapSpec(domain.QualityModifierSpecification{Modifier: domain.QualityModifierRemux}),
			wrapSpec(domain.ReleaseGroupSpecification{Pattern: `^(FraMeSToR|WiLDCAT|SiCFoI)$`}),
		},
	}

	dvWEBDL := domain.CustomFormat{
		ID:                              2,
		Name:                            "DV (WEBDL)",
		IncludeCustomFormatWhenRenaming: true,
		Specifications: []domain.CustomFormatSpecification{
			wrapSpec(domain.SourceSpecification{Source: domain.QualitySourceWEBDL}),
			wrapSpec(domain.ReleaseTitleSpecification{Pattern: `\b(dv|dovi|dolby[ .]?vision)\b`, Required: true}),
			wrapSpec(domain.ReleaseTitleSpecification{Pattern: `\bhdr\b`, Negate: true, Required: true}),
		},
	}

	trueHDAtmos := domain.CustomFormat{
		ID:                              3,
		Name:                            "TrueHD Atmos",
		IncludeCustomFormatWhenRenaming: true,
		Specifications: []domain.CustomFormatSpecification{
			wrapSpec(domain.ReleaseTitleSpecification{Pattern: `\btruehd\b`, Required: true}),
			wrapSpec(domain.ReleaseTitleSpecification{Pattern: `\batmos\b`, Required: true}),
		},
	}

	x265HD := domain.CustomFormat{
		ID:                              4,
		Name:                            "x265 (HD)",
		IncludeCustomFormatWhenRenaming: false,
		Specifications: []domain.CustomFormatSpecification{
			wrapSpec(domain.ReleaseTitleSpecification{Pattern: `\b([xh][ .]?265|hevc)\b`, Required: true}),
			wrapSpec(domain.ResolutionSpecification{Resolution: 720}),
			wrapSpec(domain.ResolutionSpecification{Resolution: 1080}),
		},
	}

	lqGroup := domain.CustomFormat{
		ID:                              5,
		Name:                            "LQ",
		IncludeCustomFormatWhenRenaming: false,
		Specifications: []domain.CustomFormatSpecification{
			wrapSpec(domain.ReleaseGroupSpecification{Pattern: `^(YIFY|YTS|RARBG)$`}),
		},
	}

	notEnglish := domain.CustomFormat{
		ID:                              6,
		Name:                            "Not English",
		IncludeCustomFormatWhenRenaming: false,
		Specifications: []domain.CustomFormatSpecification{
			wrapSpec(domain.LanguageSpecification{
				LanguageID:     domain.LanguageEnglish.ID,
				ExceptLanguage: false,
				Negate:         true,
			}),
		},
	}

	formats := []domain.CustomFormat{x265HD, remuxTier01, trueHDAtmos, dvWEBDL, lqGroup, notEnglish}
	profile := domain.QualityProfile{
		ID:   1,
		Name: "SQP-1",
		FormatItems: []domain.ProfileFormatItem{
			{FormatID: remuxTier01.ID, FormatName: remuxTier01.Name, Score: 1950},
			{FormatID: dvWEBDL.ID, FormatName: dvWEBDL.Name, Score: 1500},
			{FormatID: trueHDAtmos.ID, FormatName: trueHDAtmos.Name, Score: 5000},
			{FormatID: x265HD.ID, FormatName: x265HD.Name, Score: -10000},
			{FormatID: lqGroup.ID, FormatName: lqGroup.Name, Score: -10000},
			{FormatID: notEnglish.ID, FormatName: notEnglish.Name, Score: -10000},
		},
	}

	t.Run("Remux Tier 01 + TrueHD Atmos English", func(t *testing.T) {
		in := customformat.Input{
			SimpleReleaseTitle: "Blade.Runner.2049.2017.2160p.UHD.BluRay.Remux.HEVC.TrueHD.7.1.Atmos-FraMeSToR",
			ReleaseGroup:       "FraMeSToR",
			Quality:            domain.NewQualityModel(domain.QualityRemux2160p, domain.NewRevision()),
			Languages:          []domain.Language{domain.LanguageEnglish},
			Year:               2017,
		}
		matched, err := customformat.Calculate(formats, in)
		if err != nil {
			t.Fatalf("Calculate error: %v", err)
		}
		gotNames := make([]string, len(matched))
		for i, cf := range matched {
			gotNames[i] = cf.Name
		}
		wantNames := []string{"Remux Tier 01", "TrueHD Atmos"}
		if !slices.Equal(gotNames, wantNames) {
			t.Fatalf("matched = %v, want %v", gotNames, wantNames)
		}
		if score := customformat.Score(profile, matched); score != 6950 {
			t.Fatalf("score = %d, want 6950", score)
		}
		renaming := customformat.FormatNamesForRenaming(matched)
		if !slices.Equal(renaming, []string{"TrueHD Atmos"}) {
			t.Fatalf("renaming = %v, want [TrueHD Atmos]", renaming)
		}
	})

	t.Run("DV WEBDL without HDR", func(t *testing.T) {
		in := customformat.Input{
			SimpleReleaseTitle: "Movie.2024.2160p.WEB-DL.DDP5.1.DV.HEVC-FLUX",
			ReleaseGroup:       "FLUX",
			Quality:            domain.NewQualityModel(domain.QualityWEBDL2160p, domain.NewRevision()),
			Languages:          []domain.Language{domain.LanguageEnglish},
		}
		matched, err := customformat.Calculate(formats, in)
		if err != nil {
			t.Fatalf("Calculate error: %v", err)
		}
		if len(matched) != 1 || matched[0].Name != "DV (WEBDL)" {
			t.Fatalf("matched = %+v, want [DV (WEBDL)]", matched)
		}
		if score := customformat.Score(profile, matched); score != 1500 {
			t.Fatalf("score = %d, want 1500", score)
		}
	})

	t.Run("x265 HD + LQ + Not English penalties", func(t *testing.T) {
		in := customformat.Input{
			SimpleReleaseTitle: "Movie.2024.1080p.WEBRip.x265-YIFY",
			ReleaseGroup:       "YIFY",
			Quality:            domain.NewQualityModel(domain.QualityWEBRip1080p, domain.NewRevision()),
			Languages:          []domain.Language{domain.LanguageFrench},
		}
		matched, err := customformat.Calculate(formats, in)
		if err != nil {
			t.Fatalf("Calculate error: %v", err)
		}
		gotNames := make([]string, len(matched))
		for i, cf := range matched {
			gotNames[i] = cf.Name
		}
		wantNames := []string{"LQ", "Not English", "x265 (HD)"}
		if !slices.Equal(gotNames, wantNames) {
			t.Fatalf("matched = %v, want %v", gotNames, wantNames)
		}
		if score := customformat.Score(profile, matched); score != -30000 {
			t.Fatalf("score = %d, want -30000", score)
		}
	})
}

func TestPathologicalRegexTimeout(t *testing.T) {
	timeout := 30 * time.Millisecond
	eval := customformat.NewEvaluator(customformat.WithMatchTimeout(timeout))

	if eval.MatchTimeout() != timeout {
		t.Fatalf("MatchTimeout() = %v, want %v", eval.MatchTimeout(), timeout)
	}

	defaultEval := customformat.NewEvaluator()
	if defaultEval.MatchTimeout() != customformat.DefaultMatchTimeout {
		t.Fatalf("default MatchTimeout() = %v, want %v", defaultEval.MatchTimeout(), customformat.DefaultMatchTimeout)
	}

	spec := domain.ReleaseTitleSpecification{
		Name:    "EvilBacktrack",
		Pattern: `(a+)+$`,
	}
	in := customformat.Input{
		SimpleReleaseTitle: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaX",
	}

	start := time.Now()
	_, err := eval.EvaluateSpec(spec, in)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected timeout error on pathological regex, got nil")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("pathological regex took too long to abort: %v", elapsed)
	}
}

func TestEvaluatorConcurrentRace(t *testing.T) {
	eval := customformat.NewEvaluator()

	formats := []domain.CustomFormat{
		{
			ID:                              1,
			Name:                            "HDR",
			IncludeCustomFormatWhenRenaming: true,
			Specifications: []domain.CustomFormatSpecification{
				wrapSpec(domain.ReleaseTitleSpecification{Pattern: `\bhdr(10(\+|plus)?)?\b`}),
				wrapSpec(domain.ResolutionSpecification{Resolution: 2160}),
			},
		},
		{
			ID:   2,
			Name: "Group",
			Specifications: []domain.CustomFormatSpecification{
				wrapSpec(domain.ReleaseGroupSpecification{Pattern: `^(flux|ntb)$`}),
			},
		},
		{
			ID:   3,
			Name: "Original",
			Specifications: []domain.CustomFormatSpecification{
				wrapSpec(domain.NewOriginalLanguageSpecification("Original", false, false, false)),
			},
		},
	}

	const workers = 16
	const iters = 50
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			in := customformat.Input{
				SimpleReleaseTitle: fmt.Sprintf("Movie.%d.2160p.WEB-DL.HDR10Plus-FLUX", id),
				ReleaseGroup:       "FLUX",
				Quality:            domain.NewQualityModel(domain.QualityWEBDL2160p, domain.NewRevision()),
				Languages:          []domain.Language{domain.LanguageEnglish},
				OriginalLanguage:   domain.LanguageEnglish,
			}
			for range iters {
				matched, err := eval.Calculate(formats, in)
				if err != nil {
					errs <- err
					return
				}
				if len(matched) != 3 {
					errs <- fmt.Errorf("worker %d matched %d formats, want 3", id, len(matched))
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
