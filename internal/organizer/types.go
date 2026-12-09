package organizer

import (
	"fmt"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// MaxFileNameBytes is the standard filesystem component byte limit (255 UTF-8 bytes).
const MaxFileNameBytes = 255

// ColonReplacementFormat controls how colons are sanitized in file and folder names.
type ColonReplacementFormat int

const (
	ColonReplacementDelete         ColonReplacementFormat = 0
	ColonReplacementDash           ColonReplacementFormat = 1
	ColonReplacementSpaceDash      ColonReplacementFormat = 2
	ColonReplacementSpaceDashSpace ColonReplacementFormat = 3
	ColonReplacementSmart          ColonReplacementFormat = 4
	ColonReplacementCustom         ColonReplacementFormat = 5
)

// Valid reports whether c is a recognized ColonReplacementFormat.
func (c ColonReplacementFormat) Valid() bool {
	return c >= ColonReplacementDelete && c <= ColonReplacementCustom
}

// String returns the canonical string name for c.
func (c ColonReplacementFormat) String() string {
	switch c {
	case ColonReplacementDelete:
		return "delete"
	case ColonReplacementDash:
		return "dash"
	case ColonReplacementSpaceDash:
		return "spaceDash"
	case ColonReplacementSpaceDashSpace:
		return "spaceDashSpace"
	case ColonReplacementSmart:
		return "smart"
	case ColonReplacementCustom:
		return "custom"
	default:
		return fmt.Sprintf("ColonReplacementFormat(%d)", int(c))
	}
}

// ParseColonReplacementFormat parses a ColonReplacementFormat from its name (case-insensitive).
func ParseColonReplacementFormat(s string) (ColonReplacementFormat, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "delete":
		return ColonReplacementDelete, true
	case "dash":
		return ColonReplacementDash, true
	case "spacedash", "space_dash", "space-dash":
		return ColonReplacementSpaceDash, true
	case "spacedashspace", "space_dash_space", "space-dash-space":
		return ColonReplacementSpaceDashSpace, true
	case "smart":
		return ColonReplacementSmart, true
	case "custom":
		return ColonReplacementCustom, true
	default:
		return 0, false
	}
}

// NamingConfig mirrors Radarr's NamingConfig settings for movie files and folders.
type NamingConfig struct {
	RenameMovies                 bool                   `json:"renameMovies"`
	ReplaceIllegalCharacters     bool                   `json:"replaceIllegalCharacters"`
	ColonReplacementFormat       ColonReplacementFormat `json:"colonReplacementFormat"`
	CustomColonReplacementFormat string                 `json:"customColonReplacementFormat,omitempty"`
	StandardMovieFormat          string                 `json:"standardMovieFormat"`
	MovieFolderFormat            string                 `json:"movieFolderFormat"`
}

// DefaultNamingConfig returns Radarr's default NamingConfig values.
func DefaultNamingConfig() NamingConfig {
	return NamingConfig{
		RenameMovies:             false,
		ReplaceIllegalCharacters: true,
		ColonReplacementFormat:   ColonReplacementSmart,
		MovieFolderFormat:        "{Movie Title} ({Release Year})",
		StandardMovieFormat:      "{Movie Title} ({Release Year}) {Quality Full}",
	}
}

// MovieTranslation holds a localized title for a movie in a specific language.
type MovieTranslation struct {
	Language domain.Language `json:"language"`
	Title    string          `json:"title"`
}

// Options configures optional dependencies for Builder while keeping it pure.
type Options struct {
	// QualityDefinitions overrides Radarr's default quality titles keyed by Quality.ID.
	QualityDefinitions map[int]domain.QualityDefinition

	// Translations maps Movie.ID to available localized titles for {Movie Title:XX} tokens.
	Translations map[int64][]MovieTranslation

	// TranslationLookup optionally resolves a localized title dynamically for a movie and language.
	TranslationLookup func(movie domain.Movie, lang domain.Language) string

	// MediaInfoUpdater is an optional callback invoked when a format references a MediaInfo token
	// whose minimum schema revision exceeds movieFile.MediaInfo.SchemaRevision and movie.Path is non-empty.
	MediaInfoUpdater func(movieFile *domain.MovieFile, movie domain.Movie)

	// MaxFileNameBytes overrides the per-component UTF-8 byte limit (defaults to 255 when <= 0).
	MaxFileNameBytes int
}
