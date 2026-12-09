package domain

import (
	"fmt"
	"strings"
	"time"
)

// IndexerProxyKind identifies supported indexer proxy implementations.
type IndexerProxyKind string

const (
	IndexerProxyKindHTTP         IndexerProxyKind = "http"
	IndexerProxyKindSOCKS5       IndexerProxyKind = "socks5"
	IndexerProxyKindFlareSolverr IndexerProxyKind = "flaresolverr"
)

// Valid reports whether k is a recognized IndexerProxyKind.
func (k IndexerProxyKind) Valid() bool {
	switch k {
	case IndexerProxyKindHTTP, IndexerProxyKindSOCKS5, IndexerProxyKindFlareSolverr:
		return true
	default:
		return false
	}
}

// IndexerProxyConfig stores configuration for a proxy or FlareSolverr instance used by indexers.
type IndexerProxyConfig struct {
	ID             int64            `json:"id"`
	Kind           IndexerProxyKind `json:"kind"`
	Name           string           `json:"name"`
	Host           string           `json:"host"`
	Port           int              `json:"port"`
	Username       string           `json:"username,omitempty"`
	Password       string           `json:"password,omitempty"`
	RequestTimeout int              `json:"requestTimeout"`
	Tags           []int64          `json:"tags,omitempty"`
}

// Validate checks that proxy kind, name, host, port, and timeout satisfy structural invariants.
func (c IndexerProxyConfig) Validate() error {
	if !c.Kind.Valid() {
		return fmt.Errorf("unknown indexer proxy kind %q", c.Kind)
	}
	if strings.TrimSpace(c.Name) == "" {
		return fmt.Errorf("indexer proxy name must not be empty")
	}
	if strings.TrimSpace(c.Host) == "" {
		return fmt.Errorf("indexer proxy %q requires a host", c.Name)
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("indexer proxy %q invalid port %d: must be between 1 and 65535", c.Name, c.Port)
	}
	if c.RequestTimeout < 0 {
		return fmt.Errorf("indexer proxy %q request timeout must be non-negative", c.Name)
	}
	return nil
}

// IndexerStatEventType classifies telemetry events recorded for an indexer.
type IndexerStatEventType string

const (
	IndexerStatEventQuery  IndexerStatEventType = "query"
	IndexerStatEventRSS    IndexerStatEventType = "rss"
	IndexerStatEventGrab   IndexerStatEventType = "grab"
	IndexerStatEventAuth   IndexerStatEventType = "auth"
	IndexerStatEventFailed IndexerStatEventType = "failed"
)

// Valid reports whether e is a recognized IndexerStatEventType.
func (e IndexerStatEventType) Valid() bool {
	switch e {
	case IndexerStatEventQuery,
		IndexerStatEventRSS,
		IndexerStatEventGrab,
		IndexerStatEventAuth,
		IndexerStatEventFailed:
		return true
	default:
		return false
	}
}

// IndexerStatEvent records a single query, RSS sync, grab, or failure event for an indexer.
type IndexerStatEvent struct {
	ID           int64                `json:"id"`
	IndexerID    int64                `json:"indexerId"`
	EventType    IndexerStatEventType `json:"eventType"`
	Query        string               `json:"query,omitempty"`
	Categories   []int                `json:"categories,omitempty"`
	Successful   bool                 `json:"successful"`
	ElapsedMS    int64                `json:"elapsedMs"`
	ResultCount  int                  `json:"resultCount"`
	ErrorMessage string               `json:"errorMessage,omitempty"`
	Date         time.Time            `json:"date"`
}

// IndexerStatsSummary aggregates query, RSS, grab, failure, and latency metrics per indexer.
type IndexerStatsSummary struct {
	IndexerID                int64   `json:"indexerId"`
	IndexerName              string  `json:"indexerName"`
	NumberOfQueries          int64   `json:"numberOfQueries"`
	NumberOfGrabs            int64   `json:"numberOfGrabs"`
	NumberOfRssQueries       int64   `json:"numberOfRssQueries"`
	NumberOfFailedQueries    int64   `json:"numberOfFailedQueries"`
	NumberOfFailedGrabs      int64   `json:"numberOfFailedGrabs"`
	NumberOfFailedRssQueries int64   `json:"numberOfFailedRssQueries"`
	AverageResponseTimeMS    float64 `json:"averageResponseTime"`
}
