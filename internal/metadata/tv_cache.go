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

// CachedTVProvider wraps a TVProvider with SQLite-backed caching and optional ETag revalidation.
type CachedTVProvider struct {
	upstream   TVProvider
	store      *store.Store
	activeTTL  time.Duration
	archiveTTL time.Duration
	searchTTL  time.Duration
	nowFn      func() time.Time
}

// NewCachedTVProvider constructs a SQLite-cached TV metadata provider.
func NewCachedTVProvider(upstream TVProvider, st *store.Store, opts ...CacheConfig) *CachedTVProvider {
	c := CacheConfig{}
	if len(opts) > 0 {
		c = opts[0]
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
	return &CachedTVProvider{
		upstream:   upstream,
		store:      st,
		activeTTL:  c.ActiveTTL,
		archiveTTL: c.ArchiveTTL,
		searchTTL:  c.SearchTTL,
		nowFn:      nowFn,
	}
}

// SearchSeries caches series search results under tv:search:<normalized-query> for SearchTTL unless ForceRefresh is set.
func (p *CachedTVProvider) SearchSeries(ctx context.Context, query string) ([]domain.Series, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil, nil
	}
	normalized := strings.ToLower(strings.Join(strings.Fields(trimmed), " "))
	key := "tv:search:" + normalized
	now := p.nowFn().UTC()

	if p.store != nil && !ForceRefresh(ctx) {
		entry, err := p.store.ReadQueries().GetMetadataCache(ctx, key)
		if err == nil && isFreshCache(entry, now) {
			var cached []domain.Series
			if uerr := json.Unmarshal([]byte(entry.PayloadJson), &cached); uerr == nil {
				return cached, nil
			}
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read tv search cache: %w", err)
		}
	}

	series, err := p.upstream.SearchSeries(ctx, query)
	if err != nil {
		return nil, err
	}

	if p.store != nil {
		p.writeCache(ctx, key, series, "", now, p.searchTTL)
	}
	return series, nil
}

// LookupTVDB returns cached series details under tvdb:series:<id> when fresh, revalidates via ETag
// on expiry, or fetches fresh metadata when ForceRefresh is set in ctx.
func (p *CachedTVProvider) LookupTVDB(ctx context.Context, tvdbID int) (*TVSeriesDetails, error) {
	key := fmt.Sprintf("tvdb:series:%d", tvdbID)
	now := p.nowFn().UTC()
	force := ForceRefresh(ctx)

	var (
		hasCached     bool
		cachedDetails TVSeriesDetails
		cachedETag    string
	)

	if p.store != nil {
		entry, err := p.store.ReadQueries().GetMetadataCache(ctx, key)
		if err == nil {
			if uerr := json.Unmarshal([]byte(entry.PayloadJson), &cachedDetails); uerr == nil {
				hasCached = true
				cachedETag = entry.Etag
				if !force && isFreshCache(entry, now) {
					return &cachedDetails, nil
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read tv metadata cache: %w", err)
		}
	}

	if etagProvider, ok := p.upstream.(ETagTVProvider); ok {
		ifNoneMatch := ""
		if !force && hasCached {
			ifNoneMatch = cachedETag
		}
		details, newETag, notModified, err := etagProvider.LookupTVDBConditional(ctx, tvdbID, ifNoneMatch)
		if err != nil {
			return nil, err
		}
		if notModified && hasCached {
			ttl := p.seriesTTL(cachedDetails.Series)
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
			return &cachedDetails, nil
		}
		if details != nil {
			if p.store != nil {
				p.writeCache(ctx, key, details, newETag, now, p.seriesTTL(details.Series))
			}
			return details, nil
		}
	}

	details, err := p.upstream.LookupTVDB(ctx, tvdbID)
	if err != nil {
		return nil, err
	}
	if p.store != nil && details != nil {
		p.writeCache(ctx, key, details, "", now, p.seriesTTL(details.Series))
	}
	return details, nil
}

// LookupIMDBSeries caches IMDb-to-series lookups under tv:imdb:<id> using the series's adaptive TTL.
func (p *CachedTVProvider) LookupIMDBSeries(ctx context.Context, imdbID string) (*TVSeriesDetails, error) {
	normalized := parser.NormalizeImdbID(strings.TrimSpace(imdbID))
	keySuffix := normalized
	if keySuffix == "" {
		keySuffix = strings.TrimSpace(imdbID)
	}
	key := "tv:imdb:" + strings.ToLower(keySuffix)
	now := p.nowFn().UTC()

	if p.store != nil && !ForceRefresh(ctx) {
		entry, err := p.store.ReadQueries().GetMetadataCache(ctx, key)
		if err == nil && isFreshCache(entry, now) {
			var cached TVSeriesDetails
			if uerr := json.Unmarshal([]byte(entry.PayloadJson), &cached); uerr == nil {
				return &cached, nil
			}
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read tv imdb cache: %w", err)
		}
	}

	details, err := p.upstream.LookupIMDBSeries(ctx, imdbID)
	if err != nil {
		return nil, err
	}
	if p.store != nil && details != nil {
		ttl := p.seriesTTL(details.Series)
		p.writeCache(ctx, key, details, "", now, ttl)
		if details.Series.TVDBID > 0 {
			seriesKey := fmt.Sprintf("tvdb:series:%d", details.Series.TVDBID)
			p.writeCache(ctx, seriesKey, details, "", now, ttl)
		}
	}
	return details, nil
}

// AdaptiveTTL returns the configured cache TTL for series based on its status.
func (p *CachedTVProvider) AdaptiveTTL(series domain.Series) time.Duration {
	return p.seriesTTL(series)
}

func (p *CachedTVProvider) seriesTTL(series domain.Series) time.Duration {
	switch series.Status {
	case domain.SeriesStatusEnded, domain.SeriesStatusDeleted:
		return p.archiveTTL
	default:
		return p.activeTTL
	}
}

func (p *CachedTVProvider) writeCache(ctx context.Context, key string, val any, etag string, now time.Time, ttl time.Duration) {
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
