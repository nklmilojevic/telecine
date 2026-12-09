package parser_test

import (
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2"
	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
)

func TestRegexMatchTimeout(t *testing.T) {
	// Verify every compiled parser regex enforces a positive MatchTimeout.
	compiled := parser.CompiledRegexes()
	if len(compiled) == 0 {
		t.Fatal("expected compiled parser regexes, got 0")
	}
	for i, re := range compiled {
		if re.Timeout() <= 0 {
			t.Errorf("compiled regex #%d (%q) has non-positive MatchTimeout=%v", i, re.String(), re.Timeout())
		}
	}

	// Prove a catastrophic backtracking pattern aborts cleanly within the configured timeout.
	timeout := 50 * time.Millisecond
	re, err := parser.CompileRegex(`^(a+)+$`, regexp2.None, timeout)
	if err != nil {
		t.Fatalf("CompileRegex failed: %v", err)
	}
	if re.Timeout() != timeout {
		t.Fatalf("Timeout() = %v, want %v", re.Timeout(), timeout)
	}

	evilInput := strings.Repeat("a", 32) + "!"
	start := time.Now()
	matched, matchErr := re.MatchString(evilInput)
	elapsed := time.Since(start)

	if matched {
		t.Fatalf("expected evilInput not to match")
	}
	if matchErr == nil {
		t.Fatalf("expected timeout error on pathological input, got nil")
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("timeout took too long: %v (limit < 500ms)", elapsed)
	}
	t.Logf("pathological regex aborted in %v with err=%v", elapsed, matchErr)
}

func TestParseMoviePathAndHelpers(t *testing.T) {
	parsed := parser.ParseMoviePath("/movies/The Matrix (1999)/The.Matrix.1999.1080p.BluRay.x264-GROUP.mkv")
	if parsed == nil {
		t.Fatal("ParseMoviePath returned nil")
	}
	if parsed.PrimaryMovieTitle() != "The Matrix" || parsed.Year != 1999 || parsed.ReleaseGroup != "GROUP" {
		t.Fatalf("unexpected ParseMoviePath result: %+v", parsed)
	}
	if parsed.Quality.Quality.ID != domain.QualityBluray1080p.ID {
		t.Fatalf("unexpected quality: %+v", parsed.Quality)
	}

	// Fallback to directory name when filename has no year
	dirFallback := parser.ParseMoviePath("/movies/Inception (2010)/movie.mkv")
	if dirFallback == nil || dirFallback.PrimaryMovieTitle() != "Inception" || dirFallback.Year != 2010 {
		t.Fatalf("unexpected directory fallback result: %+v", dirFallback)
	}

	if got := parser.NormalizeTitle("The Matrix: Reloaded!"); got != "matrix reloaded" {
		t.Fatalf("NormalizeTitle = %q, want %q", got, "matrix reloaded")
	}
	if got := parser.NormalizeMovieTitle("Movie - Part 1 Special!"); got != "movie 1" {
		t.Fatalf("NormalizeMovieTitle = %q, want %q", got, "movie 1")
	}
	if got := parser.SimplifyTitle("Movie <2020> | 1080p"); got != "Movie2020 1080p" {
		t.Fatalf("SimplifyTitle = %q, want %q", got, "Movie2020 1080p")
	}
	if got := parser.ParseQualityModifiers("Movie.2020.PROPER.REAL.1080p", "Movie.2020.PROPER.REAL.1080p"); got.Revision.Version != 2 || got.Revision.Real != 1 {
		t.Fatalf("ParseQualityModifiers = %+v", got.Revision)
	}
}

func TestRomanNumerals(t *testing.T) {
	cases := []struct {
		roman string
		want  int
		ok    bool
	}{
		{"I", 1, true},
		{"IV", 4, true},
		{"IX", 9, true},
		{"XIV", 14, true},
		{"MMXXVI", 2026, true},
		{"", 0, false},
		{"INVALID", 0, false},
	}
	for _, tc := range cases {
		got, ok := parser.ParseRomanNumeral(tc.roman)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseRomanNumeral(%q) = (%d, %v), want (%d, %v)", tc.roman, got, ok, tc.want, tc.ok)
		}
	}

	formatted, err := parser.FormatRomanNumeral(19)
	if err != nil || formatted != "XIX" {
		t.Fatalf("FormatRomanNumeral(19) = (%q, %v), want (\"XIX\", nil)", formatted, err)
	}

	mapping := parser.ArabicRomanNumeralsMapping(0)
	if len(mapping) != 20 || mapping[3].Roman != "IV" || mapping[3].RomanLower != "iv" {
		t.Fatalf("unexpected mapping: len=%d, item[3]=%+v", len(mapping), mapping[3])
	}
}
