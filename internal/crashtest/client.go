package crashtest

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/invariants"
)

// FakeClient is an in-memory download client, qBittorrent by default. It
// lives outside the crashed process, so its items survive a restart. Like a
// real client, removing an item with its data deletes its output directory.
type FakeClient struct {
	cfg domain.DownloadClientConfig
	// beforeRemove runs before an item is removed; the harness uses it as an
	// abort point and to check the removal's proof at that moment.
	beforeRemove func(invariants.ClientRemoval)
	// afterRemove runs once an item and its payload are gone; removing only
	// the item does not count.
	afterRemove func()

	mu    sync.Mutex
	items []download.DownloadItem
}

var _ download.Client = (*FakeClient)(nil)

// NewFakeClient returns a client for the given database row id.
func NewFakeClient(id int64, name string) *FakeClient {
	return &FakeClient{cfg: domain.DownloadClientConfig{
		ID: id, Kind: domain.DownloadClientKindQBittorrent, Name: name, Enabled: true, Priority: 1, RemoveCompletedDownloads: true,
	}}
}

// SetItems replaces what the client reports.
func (c *FakeClient) SetItems(items ...download.DownloadItem) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = append([]download.DownloadItem(nil), items...)
}

func (c *FakeClient) Config() domain.DownloadClientConfig { return c.cfg }
func (c *FakeClient) Protocol() domain.Protocol {
	if c.cfg.Kind == domain.DownloadClientKindSABnzbd {
		return domain.ProtocolUsenet
	}
	return domain.ProtocolTorrent
}

func (c *FakeClient) Test(context.Context) (*download.ClientInfo, error) {
	return &download.ClientInfo{Name: c.cfg.Name, Version: "fake"}, nil
}

func (c *FakeClient) Add(context.Context, download.AddRequest) (string, error) {
	return "", errors.New("fake client does not grab")
}

func (c *FakeClient) GetItems(context.Context) ([]download.DownloadItem, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]download.DownloadItem(nil), c.items...), nil
}

func (c *FakeClient) RemoveItem(_ context.Context, downloadID string, deleteData bool) error {
	c.mu.Lock()
	var matched []download.DownloadItem
	for _, it := range c.items {
		if strings.EqualFold(it.DownloadID, downloadID) {
			matched = append(matched, it)
		}
	}
	c.mu.Unlock()

	// The hook may stop the process here: nothing about the item has changed.
	for _, it := range matched {
		if c.beforeRemove != nil {
			var gen time.Time
			if it.AddedAt != nil {
				gen = it.AddedAt.UTC()
			}
			c.beforeRemove(invariants.ClientRemoval{ClientID: c.cfg.ID, DownloadID: it.DownloadID, Generation: gen})
		}
	}

	c.mu.Lock()
	kept := c.items[:0]
	for _, it := range c.items {
		if !strings.EqualFold(it.DownloadID, downloadID) {
			kept = append(kept, it)
		}
	}
	c.items = kept
	c.mu.Unlock()
	if deleteData {
		for _, it := range matched {
			if it.OutputPath != "" {
				if err := os.RemoveAll(it.OutputPath); err != nil {
					return err
				}
			}
		}
	}
	if deleteData && c.afterRemove != nil {
		for range matched {
			c.afterRemove()
		}
	}
	return nil
}

func (c *FakeClient) MarkItemAsImported(context.Context, string) error { return nil }
