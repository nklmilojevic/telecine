package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/parser"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const (
	// DefaultActiveTTL is the cache lifetime for unreleased, recently released, or undated movies.
	DefaultActiveTTL = 24 * time.Hour
	// DefaultArchiveTTL is the cache lifetime for older catalog movies (> 90 days since release).
	DefaultArchiveTTL = 14 * 24 * time.Hour
	// DefaultSearchTTL is the cache lifetime for free-text search queries.
	DefaultSearchTTL = 1 * time.Hour

	archiveAgeThreshold = 90 * 24 * time.Hour
)

// CacheConfig configures CachedProvider TTLs and clock.
type CacheConfig struct {
	ActiveTTL  time.Duration
	ArchiveTTL time.Duration
	SearchTTL  time.Duration
	Now        func() time.Time
}

// CachedProvider wraps a Provider with SQLite-backed caching and optional ETag revalidation.
type CachedProvider struct {
	upstream   Provider
	store      *store.Store
	activeTTL  time.Duration
	archiveTTL time.Duration
	searchTTL  time.Duration
	nowFn      func() time.Time
}

// NewCachedProvider constructs a SQLite-cached metadata provider.
func NewCachedProvider(upstream Provider, st *store.Store, cfg ...CacheConfig) *CachedProvider {
	c := CacheConfig{}
	if len(cfg) > 0 {
		c = cfg[0]
	}
	if c.ActiveTTL <= 0 {
		c.ActiveTTL = DefaultActiveTTL
	}
	if c.ArchiveTTL <= 0 {
		c.ArchiveTTL = DefaultArchiveTTL
	}
	if c.SearchTTL <= 0 {
		c.SearchTTL = DefaultSearchTTL
	}
	nowFn := c.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &CachedProvider{
		upstream:   upstream,
		store:      st,
		activeTTL:  c.ActiveTTL,
		archiveTTL: c.ArchiveTTL,
		searchTTL:  c.SearchTTL,
		nowFn:      nowFn,
	}
}

// Search caches search results under metadata_cache for SearchTTL unless ForceRefresh is set.
func (p *CachedProvider) Search(ctx context.Context, query string) ([]domain.Movie, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil, nil
	}
	key := "tmdb:search:" + strings.ToLower(trimmed)
	now := p.nowFn().UTC()

	if p.store != nil && !ForceRefresh(ctx) {
		entry, err := p.store.ReadQueries().GetMetadataCache(ctx, key)
		if err == nil && isFreshCache(entry, now) {
			var cached []domain.Movie
			if uerr := json.Unmarshal([]byte(entry.PayloadJson), &cached); uerr == nil {
				return cached, nil
			}
		}
	}

	movies, err := p.upstream.Search(ctx, query)
	if err != nil {
		return nil, err
	}

	if p.store != nil {
		p.writeCache(ctx, key, movies, "", now, p.searchTTL)
	}
	return movies, nil
}

// LookupTMDB returns cached movie metadata when fresh, revalidates via ETag on expiry,
// or fetches fresh metadata when ForceRefresh is set in ctx.
func (p *CachedProvider) LookupTMDB(ctx context.Context, tmdbID int) (*domain.Movie, error) {
	key := fmt.Sprintf("tmdb:movie:%d", tmdbID)
	now := p.nowFn().UTC()
	force := ForceRefresh(ctx)

	var (
		hasCached   bool
		cachedMovie domain.Movie
		cachedETag  string
	)

	if p.store != nil {
		entry, err := p.store.ReadQueries().GetMetadataCache(ctx, key)
		if err == nil {
			if uerr := json.Unmarshal([]byte(entry.PayloadJson), &cachedMovie); uerr == nil {
				hasCached = true
				cachedETag = entry.Etag
				if !force && isFreshCache(entry, now) {
					return &cachedMovie, nil
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read metadata cache: %w", err)
		}
	}

	if etagProvider, ok := p.upstream.(ETagProvider); ok {
		ifNoneMatch := ""
		if !force && hasCached {
			ifNoneMatch = cachedETag
		}
		movie, newETag, notModified, err := etagProvider.LookupTMDBConditional(ctx, tmdbID, ifNoneMatch)
		if err != nil {
			return nil, err
		}
		if notModified && hasCached {
			ttl := p.movieTTL(cachedMovie, now)
			effectiveETag := cachedETag
			if newETag != "" {
				effectiveETag = newETag
			}
			if p.store != nil {
				_, _ = p.store.WriteQueries().TouchMetadataCache(ctx, sqlc.TouchMetadataCacheParams{
					Etag:      effectiveETag,
					FetchedAt: now.Format(time.RFC3339),
					ExpiresAt: now.Add(ttl).Format(time.RFC3339),
					CacheKey:  key,
				})
			}
			return &cachedMovie, nil
		}
		if movie != nil {
			if p.store != nil {
				p.writeCache(ctx, key, movie, newETag, now, p.movieTTL(*movie, now))
			}
			return movie, nil
		}
	}

	movie, err := p.upstream.LookupTMDB(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	if p.store != nil && movie != nil {
		p.writeCache(ctx, key, movie, "", now, p.movieTTL(*movie, now))
	}
	return movie, nil
}

// LookupIMDB caches IMDb-to-movie lookups using the movie's adaptive TTL.
func (p *CachedProvider) LookupIMDB(ctx context.Context, imdbID string) (*domain.Movie, error) {
	normalized := parser.NormalizeImdbID(strings.TrimSpace(imdbID))
	keySuffix := normalized
	if keySuffix == "" {
		keySuffix = strings.TrimSpace(imdbID)
	}
	key := "tmdb:imdb:" + strings.ToLower(keySuffix)
	now := p.nowFn().UTC()

	if p.store != nil && !ForceRefresh(ctx) {
		entry, err := p.store.ReadQueries().GetMetadataCache(ctx, key)
		if err == nil && isFreshCache(entry, now) {
			var cached domain.Movie
			if uerr := json.Unmarshal([]byte(entry.PayloadJson), &cached); uerr == nil {
				return &cached, nil
			}
		}
	}

	movie, err := p.upstream.LookupIMDB(ctx, imdbID)
	if err != nil {
		return nil, err
	}
	if p.store != nil && movie != nil {
		ttl := p.movieTTL(*movie, now)
		p.writeCache(ctx, key, movie, "", now, ttl)
		if movie.TMDBID > 0 {
			movieKey := fmt.Sprintf("tmdb:movie:%d", movie.TMDBID)
			p.writeCache(ctx, movieKey, movie, "", now, ttl)
		}
	}
	return movie, nil
}

// Collection caches TMDB collection metadata for ActiveTTL unless ForceRefresh is set.
func (p *CachedProvider) Collection(ctx context.Context, collectionID int) (*domain.Collection, error) {
	key := fmt.Sprintf("tmdb:collection:%d", collectionID)
	now := p.nowFn().UTC()

	if p.store != nil && !ForceRefresh(ctx) {
		entry, err := p.store.ReadQueries().GetMetadataCache(ctx, key)
		if err == nil && isFreshCache(entry, now) {
			var cached domain.Collection
			if uerr := json.Unmarshal([]byte(entry.PayloadJson), &cached); uerr == nil {
				return &cached, nil
			}
		}
	}

	col, err := p.upstream.Collection(ctx, collectionID)
	if err != nil {
		return nil, err
	}
	if p.store != nil && col != nil {
		p.writeCache(ctx, key, col, "", now, p.activeTTL)
	}
	return col, nil
}

// AdaptiveTTL returns the configured cache TTL for movie at now.
func (p *CachedProvider) AdaptiveTTL(movie domain.Movie, now time.Time) time.Duration {
	return p.movieTTL(movie, now.UTC())
}

func (p *CachedProvider) movieTTL(movie domain.Movie, now time.Time) time.Duration {
	latest := latestMovieReleaseDate(movie)
	if latest == nil {
		return p.activeTTL
	}
	if latest.Before(now.Add(-archiveAgeThreshold)) {
		return p.archiveTTL
	}
	return p.activeTTL
}

func latestMovieReleaseDate(movie domain.Movie) *time.Time {
	var latest *time.Time
	for _, candidate := range []*time.Time{movie.InCinemas, movie.DigitalRelease, movie.PhysicalRelease} {
		if candidate == nil {
			continue
		}
		if latest == nil || candidate.After(*latest) {
			t := candidate.UTC()
			latest = &t
		}
	}
	return latest
}

func isFreshCache(entry sqlc.MetadataCache, now time.Time) bool {
	expiresAt, err := parseCacheTime(entry.ExpiresAt)
	if err != nil {
		return false
	}
	return now.Before(expiresAt)
}

func parseCacheTime(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	return t.UTC(), err
}

func (p *CachedProvider) writeCache(ctx context.Context, key string, val any, etag string, now time.Time, ttl time.Duration) {
	payload, err := json.Marshal(val)
	if err != nil {
		return
	}
	_, _ = p.store.WriteQueries().UpsertMetadataCache(ctx, sqlc.UpsertMetadataCacheParams{
		CacheKey:    key,
		PayloadJson: string(payload),
		Etag:        etag,
		FetchedAt:   now.Format(time.RFC3339),
		ExpiresAt:   now.Add(ttl).Format(time.RFC3339),
	})
}
