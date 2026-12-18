package organizer

import (
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// A file folder is the movie's alone only when no folder segment of the
// naming format holds a file token, whether or not that token renders
// empty for a given file.
func TestTheFileFolderIsReleaseIndependentOnlyWithoutFileTokens(t *testing.T) {
	movie := domain.Movie{Title: "Dune", Year: 2021}
	for format, want := range map[string]bool{
		"{Movie Title} ({Release Year})":                    true,
		"Extras/{Movie CleanTitle} ({Release Year})":        true,
		"{Movie Title} ({Release Year})/{Quality Title}":    false,
		"{Movie Title}/{Edition Tags}":                      false,
		"{Movie Title}/{Movie Title} {Quality Title}":       true,
		"{Movie Title}/Feature {Quality Full}":              true,
		"Extras/{Quality Proper}.":                          false,
		"Extras/{Imdb Id} {Quality Proper}":                 false,
		"{Movie Title}/_{Quality Real}":                     false,
		"{Movie Title}/{Movie Title}.{Quality Real}":        true,
		"{Movie CollectionThe}/{Movie Title} {Imdb Id}":     true,
		"{Quality Title}/{Movie Title}":                     false,
		"{MediaInfo VideoDynamicRange}/{Movie Title}":       false,
		"{Movie Title}/{MediaInfo VideoDynamicRangeType}/x": false,
		"{Custom Format:HDR}/{Movie Title}":                 false,
		"{Edition Tags}/{Movie Title}":                      false,
		"{Release Group}/{Movie Title}":                     false,
	} {
		b := NewBuilder(NamingConfig{RenameMovies: true, StandardMovieFormat: format, MovieFolderFormat: "{Movie Title}"})
		if got := b.FileFolderIsReleaseIndependent(movie); got != want {
			t.Errorf("%q: %v, want %v", format, got, want)
		}
	}
	if !NewBuilder(NamingConfig{StandardMovieFormat: "{Quality Title}/{Movie Title}"}).FileFolderIsReleaseIndependent(movie) {
		t.Error("a file kept under its original name has no folder of its own")
	}
}
