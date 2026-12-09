package metadata

import (
	"context"
	"errors"

	"github.com/nklmilojevic/telecine/internal/domain"
)

var (
	// ErrNotFound indicates the requested movie or collection was not found by the metadata provider.
	ErrNotFound = errors.New("metadata not found")
	// ErrUnauthorized indicates the metadata provider rejected the configured credentials.
	ErrUnauthorized = errors.New("metadata provider unauthorized")
	// ErrProxyDisabled indicates the optional radarr_proxy provider is disabled or misconfigured.
	ErrProxyDisabled = errors.New("radarr_proxy metadata provider is disabled")
)

// Provider resolves movie and collection metadata from an upstream metadata source.
type Provider interface {
	Search(ctx context.Context, query string) ([]domain.Movie, error)
	LookupTMDB(ctx context.Context, tmdbID int) (*domain.Movie, error)
	LookupIMDB(ctx context.Context, imdbID string) (*domain.Movie, error)
	Collection(ctx context.Context, collectionID int) (*domain.Collection, error)
}

// ETagProvider is optionally implemented by providers supporting HTTP If-None-Match revalidation.
type ETagProvider interface {
	LookupTMDBConditional(ctx context.Context, tmdbID int, etag string) (movie *domain.Movie, newETag string, notModified bool, err error)
}

type forceRefreshKey struct{}

// WithForceRefresh returns a context that instructs CachedProvider to bypass fresh cached entries.
func WithForceRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, forceRefreshKey{}, true)
}

// ForceRefresh reports whether ctx requests bypassing fresh cached entries.
func ForceRefresh(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(forceRefreshKey{}).(bool)
	return v
}
