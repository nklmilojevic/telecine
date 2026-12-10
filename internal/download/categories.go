package download

import (
	"context"
	"fmt"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// CategoryLister is an optional Client capability for listing downloads filtered by categories.
type CategoryLister interface {
	GetItemsForCategories(ctx context.Context, categories []string) ([]DownloadItem, error)
}

// MediaCategoryClient is an optional Client capability for media-aware category resolution and filtering.
type MediaCategoryClient interface {
	Client
	CategoryLister
	CategoryForMedia(mediaType domain.MediaType) string
}

// ListOptions customizes download item listing across categories.
type ListOptions struct {
	Categories []string
}

type categoryConfig struct {
	defaultCat string
	movieCat   string
	tvCat      string
}

func newCategoryConfig(defaultCat, movieCat, tvCat string) categoryConfig {
	return categoryConfig{
		defaultCat: strings.TrimSpace(defaultCat),
		movieCat:   strings.TrimSpace(movieCat),
		tvCat:      strings.TrimSpace(tvCat),
	}
}

func (c categoryConfig) forMedia(mediaType domain.MediaType) string {
	switch mediaType {
	case domain.MediaTypeSeries:
		if c.tvCat != "" {
			return c.tvCat
		}
		return c.defaultCat
	case domain.MediaTypeMovie:
		if c.movieCat != "" {
			return c.movieCat
		}
		return c.defaultCat
	default:
		if c.defaultCat != "" {
			return c.defaultCat
		}
		if c.movieCat != "" {
			return c.movieCat
		}
		return c.tvCat
	}
}

func (c categoryConfig) resolveAdd(req AddRequest) string {
	if cat := strings.TrimSpace(req.Category); cat != "" {
		return cat
	}
	if req.MediaType != "" {
		return c.forMedia(req.MediaType)
	}
	if c.defaultCat != "" {
		return c.defaultCat
	}
	return c.movieCat
}

func (c categoryConfig) configuredCategories() []string {
	return normalizeCategories([]string{c.defaultCat, c.movieCat, c.tvCat})
}

func normalizeCategories(categories []string) []string {
	if len(categories) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(categories))
	out := make([]string, 0, len(categories))
	for _, raw := range categories {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func containsWildcardCategory(categories []string) bool {
	for _, cat := range categories {
		if cat == "*" {
			return true
		}
	}
	return false
}

func categoryMatches(filterCats []string, itemCat string) bool {
	if len(filterCats) == 0 || containsWildcardCategory(filterCats) {
		return true
	}
	trimmedItem := strings.TrimSpace(itemCat)
	for _, cat := range filterCats {
		if strings.EqualFold(cat, trimmedItem) {
			return true
		}
	}
	return false
}

func matchingCategoryLabel(filterCats, labels []string) (string, bool) {
	if len(filterCats) == 0 || containsWildcardCategory(filterCats) {
		if len(labels) > 0 {
			return strings.TrimSpace(labels[0]), true
		}
		return "", true
	}
	for _, label := range labels {
		trimmed := strings.TrimSpace(label)
		for _, cat := range filterCats {
			if strings.EqualFold(trimmed, cat) {
				return trimmed, true
			}
		}
	}
	return "", false
}

func firstNonEmptyCategory(primary, fallback string) string {
	if trimmed := strings.TrimSpace(primary); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(fallback)
}

func categoryForSettings(mediaType domain.MediaType, movieCat, tvCat string) string {
	if mediaType == domain.MediaTypeSeries && strings.TrimSpace(tvCat) != "" {
		return strings.TrimSpace(tvCat)
	}
	return strings.TrimSpace(movieCat)
}

// CategoryForMedia resolves the configured download category for mediaType on client.
func CategoryForMedia(client Client, mediaType domain.MediaType) string {
	if client == nil {
		return ""
	}
	if mc, ok := client.(interface{ CategoryForMedia(domain.MediaType) string }); ok {
		return mc.CategoryForMedia(mediaType)
	}
	switch s := client.Config().Settings.(type) {
	case domain.QBittorrentSettings:
		return categoryForSettings(mediaType, s.Category, s.TVCategory)
	case *domain.QBittorrentSettings:
		if s != nil {
			return categoryForSettings(mediaType, s.Category, s.TVCategory)
		}
	case domain.TransmissionSettings:
		return categoryForSettings(mediaType, s.Category, s.TVCategory)
	case *domain.TransmissionSettings:
		if s != nil {
			return categoryForSettings(mediaType, s.Category, s.TVCategory)
		}
	case domain.SABnzbdSettings:
		return categoryForSettings(mediaType, s.Category, s.TVCategory)
	case *domain.SABnzbdSettings:
		if s != nil {
			return categoryForSettings(mediaType, s.Category, s.TVCategory)
		}
	case domain.NZBGetSettings:
		return categoryForSettings(mediaType, s.Category, s.TVCategory)
	case *domain.NZBGetSettings:
		if s != nil {
			return categoryForSettings(mediaType, s.Category, s.TVCategory)
		}
	}
	return ""
}

// ListForCategories retrieves download items from client filtered by any matching category.
// When categories is empty, it returns client.GetItems(ctx).
func ListForCategories(ctx context.Context, client Client, categories []string) ([]DownloadItem, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: client must not be nil", ErrInvalidConfig)
	}
	cats := normalizeCategories(categories)
	if len(cats) == 0 {
		return client.GetItems(ctx)
	}
	if cl, ok := client.(CategoryLister); ok {
		return cl.GetItemsForCategories(ctx, cats)
	}
	items, err := client.GetItems(ctx)
	if err != nil {
		return nil, err
	}
	if containsWildcardCategory(cats) {
		return items, nil
	}
	filtered := make([]DownloadItem, 0, len(items))
	for _, item := range items {
		if categoryMatches(cats, item.Category) {
			filtered = append(filtered, item)
		}
	}
	return filtered, nil
}

// List retrieves download items from client honoring opts.Categories.
func List(ctx context.Context, client Client, opts ListOptions) ([]DownloadItem, error) {
	return ListForCategories(ctx, client, opts.Categories)
}

// ExtractCategories extracts movie and TV categories from raw client settings maps,
// recognizing Radarr (movieCategory), Sonarr (tvCategory), and generic (category) keys.
func ExtractCategories(settings map[string]any) (movieCat, tvCat string) {
	if len(settings) == 0 {
		return "", ""
	}
	movieCat = lookupStringSetting(settings, "movieCategory")
	tvCat = lookupStringSetting(settings, "tvCategory")
	genericCat := lookupStringSetting(settings, "category")

	if movieCat == "" {
		movieCat = genericCat
	}
	if tvCat == "" {
		tvCat = genericCat
	}
	return movieCat, tvCat
}

func lookupStringSetting(settings map[string]any, key string) string {
	if raw, ok := settings[key]; ok {
		if s, ok := raw.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	for k, raw := range settings {
		if strings.EqualFold(strings.TrimSpace(k), key) {
			if s, ok := raw.(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}
