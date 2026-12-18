package crashtest

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/download"
	"github.com/nklmilojevic/telecine/internal/invariants"
)

// FakeClient is an in-memory download client, qBittorrent by default. It
// lives outside the crashed process, so its items survive a restart. Like a
// real client, removing an item with its data deletes its output directory.
type FakeClient struct {
	cfg domain.DownloadClientConfig
	// The hooks are guarded by mu: a restarted service gets its own while
	// the crashed one is still parked.
	//
	// beforeRemove runs before an item is removed; the harness uses it as an
	// abort point and to check the removal's proof at that moment.
	beforeRemove func(invariants.ClientRemoval)
	// afterRemove runs once an item and its payload are gone; removing only
	// the item does not count.
	afterRemove func()

	mu    sync.Mutex
	items []download.DownloadItem
	// hideGeneration makes the client report no item identity, as a
	// blackhole or a client without timestamps does.
	hideGeneration bool
	// unreachable makes every listing fail, as a client that is down does.
	unreachable bool
	// listed, when set, runs after each listing, outside the lock: a test
	// changes the world between a listing and what follows it.
	listed func()
	// removing, when set, runs as RemoveItem is called, outside the lock:
	// a test acts while the service is removing an item.
	removing func()
	// refuseRemoval, when set, is what the next RemoveItemOutsideRoots
	// returns, once, deleting nothing: a refusal raised by the delete
	// itself, after the service's own checks passed.
	refuseRemoval error
}

// setRefuseRemoval makes the next RemoveItemOutsideRoots refuse with err.
func (c *FakeClient) setRefuseRemoval(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refuseRemoval = err
}

// setListed replaces the hook every listing runs.
func (c *FakeClient) setListed(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listed = f
}

// setRemoving replaces the hook every RemoveItem call runs first.
func (c *FakeClient) setRemoving(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removing = f
}

// ErrUnreachable is what an unreachable FakeClient returns.
var ErrUnreachable = errors.New("fake client is unreachable")

// HideGeneration makes the client report items without an added time, so
// that no generation identifies them.
func (c *FakeClient) HideGeneration(hide bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hideGeneration = hide
}

// SetUnreachable makes listing the client's items fail until it is reset.
func (c *FakeClient) SetUnreachable(down bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unreachable = down
}

var _ download.Client = (*FakeClient)(nil)

// NewFakeClient returns a client for the given database row id.
func NewFakeClient(id int64, name string) *FakeClient {
	return &FakeClient{cfg: domain.DownloadClientConfig{
		ID: id, Kind: domain.DownloadClientKindQBittorrent, Name: name, Enabled: true, Priority: 1, RemoveCompletedDownloads: true,
	}}
}

// setRemovalHooks replaces the hooks RemoveItem calls.
func (c *FakeClient) setRemovalHooks(before func(invariants.ClientRemoval), after func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.beforeRemove, c.afterRemove = before, after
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
	if c.unreachable {
		c.mu.Unlock()
		return nil, ErrUnreachable
	}
	items := append([]download.DownloadItem(nil), c.items...)
	if c.hideGeneration {
		for i := range items {
			items[i].AddedAt = nil
		}
	}
	listed := c.listed
	c.mu.Unlock()
	if listed != nil {
		listed()
	}
	return items, nil
}

func (c *FakeClient) RemoveItem(_ context.Context, downloadID string, deleteData bool) error {
	c.mu.Lock()
	removing := c.removing
	c.mu.Unlock()
	if removing != nil {
		removing()
	}
	c.mu.Lock()
	beforeRemove, afterRemove := c.beforeRemove, c.afterRemove
	var matched []download.DownloadItem
	for _, it := range c.items {
		if strings.EqualFold(it.DownloadID, downloadID) {
			if c.hideGeneration {
				it.AddedAt = nil
			}
			matched = append(matched, it)
		}
	}
	c.mu.Unlock()

	// The hook may stop the process here: nothing about the item has changed.
	for _, it := range matched {
		if beforeRemove != nil {
			beforeRemove(invariants.ClientRemoval{ClientID: c.cfg.ID, DownloadID: it.DownloadID, Generation: download.Generation(c.cfg.Kind, it)})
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
	if deleteData && afterRemove != nil {
		for range matched {
			afterRemove()
		}
	}
	return nil
}

// RemoveItemOutsideRoots checks the item against roots as a blackhole does,
// then removes it: the fake's files are its own fixture's.
func (c *FakeClient) RemoveItemOutsideRoots(ctx context.Context, downloadID string, roots []string) error {
	c.mu.Lock()
	refuse := c.refuseRemoval
	c.refuseRemoval = nil
	c.mu.Unlock()
	if refuse != nil {
		return refuse
	}
	if err := download.CheckRemovalOutsideRoots(c.cfg, downloadID, roots); err != nil {
		return err
	}
	return c.RemoveItem(ctx, downloadID, true)
}

func (c *FakeClient) MarkItemAsImported(context.Context, string) error { return nil }
