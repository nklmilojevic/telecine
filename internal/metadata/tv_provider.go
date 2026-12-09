package metadata

import (
	"context"
	"errors"
	"strings"
	"unicode"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// TVSeriesDetails bundles a series record with its episode list returned by a TV metadata provider.
type TVSeriesDetails struct {
	Series   domain.Series    `json:"series"`
	Episodes []domain.Episode `json:"episodes"`
}

// TVProvider resolves TV series and episode metadata from an upstream metadata source.
type TVProvider interface {
	SearchSeries(ctx context.Context, query string) ([]domain.Series, error)
	LookupTVDB(ctx context.Context, tvdbID int) (*TVSeriesDetails, error)
	LookupIMDBSeries(ctx context.Context, imdbID string) (*TVSeriesDetails, error)
}

// ETagTVProvider is optionally implemented by TV providers supporting HTTP If-None-Match revalidation.
type ETagTVProvider interface {
	LookupTVDBConditional(ctx context.Context, tvdbID int, etag string) (details *TVSeriesDetails, newETag string, notModified bool, err error)
}

var errNoTVProvider = errors.New("no tv metadata provider configured")

// FallbackTVProvider tries a primary TVProvider (typically SkyHook) and falls back to a secondary
// TVProvider (typically TMDB TV) on upstream errors other than context cancellation.
type FallbackTVProvider struct {
	primary  TVProvider
	fallback TVProvider
}

// NewFallbackTVProvider constructs a FallbackTVProvider using primary with an optional fallback.
func NewFallbackTVProvider(primary, fallback TVProvider) *FallbackTVProvider {
	return &FallbackTVProvider{
		primary:  primary,
		fallback: fallback,
	}
}

// SearchSeries searches primary and falls back to fallback on non-cancellation errors.
func (p *FallbackTVProvider) SearchSeries(ctx context.Context, query string) ([]domain.Series, error) {
	if p == nil || (p.primary == nil && p.fallback == nil) {
		return nil, errNoTVProvider
	}
	if p.primary == nil {
		return p.fallback.SearchSeries(ctx, query)
	}
	res, err := p.primary.SearchSeries(ctx, query)
	if err == nil {
		return res, nil
	}
	if !shouldFallbackTV(ctx, err) || p.fallback == nil {
		return nil, err
	}
	return p.fallback.SearchSeries(ctx, query)
}

// LookupTVDB resolves TVDB series details from primary, falling back to fallback on non-cancellation errors.
func (p *FallbackTVProvider) LookupTVDB(ctx context.Context, tvdbID int) (*TVSeriesDetails, error) {
	if p == nil || (p.primary == nil && p.fallback == nil) {
		return nil, errNoTVProvider
	}
	if p.primary == nil {
		return p.fallback.LookupTVDB(ctx, tvdbID)
	}
	res, err := p.primary.LookupTVDB(ctx, tvdbID)
	if err == nil {
		return res, nil
	}
	if !shouldFallbackTV(ctx, err) || p.fallback == nil {
		return nil, err
	}
	return p.fallback.LookupTVDB(ctx, tvdbID)
}

// LookupTVDBConditional performs conditional ETag lookup against primary when supported,
// falling back to an unconditional fallback lookup on non-cancellation errors.
func (p *FallbackTVProvider) LookupTVDBConditional(ctx context.Context, tvdbID int, etag string) (*TVSeriesDetails, string, bool, error) {
	if p == nil || (p.primary == nil && p.fallback == nil) {
		return nil, "", false, errNoTVProvider
	}
	if p.primary == nil {
		details, err := p.fallback.LookupTVDB(ctx, tvdbID)
		return details, "", false, err
	}

	var (
		details     *TVSeriesDetails
		newETag     string
		notModified bool
		err         error
	)
	if etagPrimary, ok := p.primary.(ETagTVProvider); ok {
		details, newETag, notModified, err = etagPrimary.LookupTVDBConditional(ctx, tvdbID, etag)
	} else {
		details, err = p.primary.LookupTVDB(ctx, tvdbID)
	}
	if err == nil {
		return details, newETag, notModified, nil
	}
	if !shouldFallbackTV(ctx, err) || p.fallback == nil {
		return nil, "", false, err
	}
	fbDetails, fbErr := p.fallback.LookupTVDB(ctx, tvdbID)
	return fbDetails, "", false, fbErr
}

// LookupIMDBSeries resolves IMDb series details from primary, falling back to fallback on non-cancellation errors.
func (p *FallbackTVProvider) LookupIMDBSeries(ctx context.Context, imdbID string) (*TVSeriesDetails, error) {
	if p == nil || (p.primary == nil && p.fallback == nil) {
		return nil, errNoTVProvider
	}
	if p.primary == nil {
		return p.fallback.LookupIMDBSeries(ctx, imdbID)
	}
	res, err := p.primary.LookupIMDBSeries(ctx, imdbID)
	if err == nil {
		return res, nil
	}
	if !shouldFallbackTV(ctx, err) || p.fallback == nil {
		return nil, err
	}
	return p.fallback.LookupIMDBSeries(ctx, imdbID)
}

func shouldFallbackTV(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return false
	}
	return true
}

func slugifyTitle(title string) string {
	trimmed := strings.TrimSpace(strings.ToLower(title))
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	lastDash := false
	for _, r := range trimmed {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		case !lastDash && b.Len() > 0:
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

var iso6392To6391 = map[string]string{
	"afr": "af", "alb": "sq", "sqi": "sq", "ara": "ar", "ben": "bn", "bos": "bs",
	"bul": "bg", "cat": "ca", "ces": "cs", "cze": "cs", "chi": "zh", "zho": "zh",
	"dan": "da", "deu": "de", "ger": "de", "dut": "nl", "nld": "nl", "ell": "el",
	"gre": "el", "eng": "en", "est": "et", "fas": "fa", "per": "fa", "fin": "fi",
	"fra": "fr", "fre": "fr", "geo": "ka", "kat": "ka", "gle": "ga", "heb": "he",
	"hin": "hi", "hrv": "hr", "hun": "hu", "ice": "is", "isl": "is", "ind": "id",
	"ita": "it", "jpn": "ja", "kan": "kn", "kor": "ko", "lav": "lv", "lit": "lt",
	"mac": "mk", "mkd": "mk", "mal": "ml", "mar": "mr", "mon": "mn", "nob": "no",
	"nor": "no", "pol": "pl", "por": "pt", "roh": "rm", "ron": "ro", "rum": "ro",
	"rus": "ru", "slk": "sk", "slo": "sk", "slv": "sl", "spa": "es", "srp": "sr",
	"swe": "sv", "tam": "ta", "tel": "te", "tgl": "tl", "tha": "th", "tur": "tr",
	"ukr": "uk", "urd": "ur", "vie": "vi",
}

func mapLanguageCode(code string) domain.Language {
	trimmed := strings.TrimSpace(strings.ToLower(code))
	if trimmed == "" {
		return domain.LanguageUnknown
	}
	if len(trimmed) == 2 {
		return mapISO6391(trimmed)
	}
	if two, ok := iso6392To6391[trimmed]; ok {
		return mapISO6391(two)
	}
	if lang, ok := domain.LanguageByName(trimmed); ok {
		return lang
	}
	return domain.LanguageUnknown
}
