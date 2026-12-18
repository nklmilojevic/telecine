package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const blackholeTempSuffix = ".telecine.tmp"

var blackholePartialSuffixes = []string{
	blackholeTempSuffix,
	".!qb",
	".part",
	".downloading",
}

type blackholeClient struct {
	cfg        domain.DownloadClientConfig
	settings   domain.BlackholeSettings
	categories categoryConfig
	scrubber   *secretScrubber
}

func newBlackholeClient(cfg domain.DownloadClientConfig, s domain.BlackholeSettings, opts clientOptions) (*blackholeClient, error) {
	if s.Protocol != domain.ProtocolTorrent && s.Protocol != domain.ProtocolUsenet {
		return nil, fmt.Errorf("%w: blackhole protocol must be torrent or usenet, got %q", ErrInvalidConfig, s.Protocol)
	}
	if strings.TrimSpace(s.Folder) == "" {
		return nil, fmt.Errorf("%w: blackhole folder must not be empty", ErrInvalidConfig)
	}
	return &blackholeClient{
		cfg:        cfg,
		settings:   s,
		categories: newCategoryConfig("", opts.movieCategory, opts.tvCategory),
		scrubber:   newSecretScrubber(opts.redactor),
	}, nil
}

func (c *blackholeClient) Config() domain.DownloadClientConfig {
	return c.cfg
}

func (c *blackholeClient) Protocol() domain.Protocol {
	return c.settings.Protocol
}

func (c *blackholeClient) CategoryForMedia(mediaType domain.MediaType) string {
	return c.categories.forMedia(mediaType)
}

func (c *blackholeClient) Test(_ context.Context) (*ClientInfo, error) {
	folder := filepath.Clean(strings.TrimSpace(c.settings.Folder))
	if err := ensureDir(folder); err != nil {
		return nil, c.scrubber.wrap(ErrInvalidConfig, "blackhole folder %q: %s", folder, err.Error())
	}

	var roots []string
	if watch := strings.TrimSpace(c.settings.WatchFolder); watch != "" {
		cleanWatch := filepath.Clean(watch)
		if err := ensureDir(cleanWatch); err != nil {
			return nil, c.scrubber.wrap(ErrInvalidConfig, "blackhole watch folder %q: %s", cleanWatch, err.Error())
		}
		roots = appendUniqueString(roots, cleanWatch)
	} else {
		roots = appendUniqueString(roots, folder)
	}

	return &ClientInfo{
		Name:        c.cfg.Name,
		Version:     "1.0",
		OutputRoots: roots,
	}, nil
}

func ensureDir(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("not a directory")
	}
	return nil
}

func (c *blackholeClient) Add(_ context.Context, req AddRequest) (string, error) {
	folder := filepath.Clean(strings.TrimSpace(c.settings.Folder))
	if err := ensureDir(folder); err != nil {
		return "", c.scrubber.wrap(ErrInvalidConfig, "blackhole folder %q: %s", folder, err.Error())
	}

	var payload []byte
	defaultExt := ".torrent"
	if c.settings.Protocol == domain.ProtocolUsenet {
		defaultExt = ".nzb"
	}

	switch {
	case len(req.Data) > 0:
		payload = req.Data
	case strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.DownloadURL)), "magnet:"):
		if !c.settings.SaveMagnetFiles {
			return "", c.scrubber.wrap(ErrInvalidConfig, "blackhole client has saveMagnetFiles disabled")
		}
		payload = []byte(strings.TrimSpace(req.DownloadURL))
		defaultExt = strings.TrimSpace(c.settings.MagnetFileExtension)
		if defaultExt == "" {
			defaultExt = ".magnet"
		} else if !strings.HasPrefix(defaultExt, ".") {
			defaultExt = "." + defaultExt
		}
	default:
		return "", c.scrubber.wrap(ErrInvalidConfig, "blackhole add requires Data or magnet DownloadURL when saveMagnetFiles is enabled")
	}

	filename, err := resolveBlackholeFilename(req.Filename, req.Title, defaultExt)
	if err != nil {
		return "", c.scrubber.wrapErr(ErrInvalidConfig, "invalid blackhole filename", err)
	}

	category, err := validateBlackholeCategory(c.categories.resolveAdd(req))
	if err != nil {
		return "", c.scrubber.wrapErr(ErrInvalidConfig, "invalid blackhole category", err)
	}

	targetDir := folder
	entryRel := filename
	if category != "" {
		targetDir = filepath.Join(folder, category)
		if !isDirectChild(folder, targetDir) {
			return "", c.scrubber.wrap(ErrInvalidConfig, "category path escapes blackhole folder")
		}
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return "", c.scrubber.wrapErr(ErrRequestFailed, "create blackhole category folder", err)
		}
		entryRel = category + "/" + filename
	}

	dst := filepath.Join(targetDir, filename)
	if !isDirectChild(targetDir, dst) {
		return "", c.scrubber.wrap(ErrInvalidConfig, "target path escapes blackhole folder")
	}

	if err := writeFileAtomic(dst, payload); err != nil {
		return "", c.scrubber.wrapErr(ErrRequestFailed, "write blackhole file", err)
	}

	if hash := strings.TrimSpace(req.InfoHash); hash != "" {
		return strings.ToUpper(hash), nil
	}
	return blackholeEntryID(entryRel), nil
}

func validateBlackholeCategory(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsRune(trimmed, '\x00') ||
		strings.Contains(trimmed, "/") ||
		strings.Contains(trimmed, `\`) ||
		strings.Contains(trimmed, "..") ||
		filepath.IsAbs(trimmed) ||
		trimmed == "." ||
		filepath.Base(trimmed) != trimmed {
		return "", errors.New("path traversal or directory separator is not allowed in category")
	}
	return trimmed, nil
}

func resolveBlackholeFilename(rawFilename, title, defaultExt string) (string, error) {
	name := strings.TrimSpace(rawFilename)
	if name == "" {
		base := sanitizeBlackholeTitle(title)
		if base == "" {
			base = "release"
		}
		name = base + defaultExt
	}

	if strings.ContainsRune(name, '\x00') ||
		strings.Contains(name, "/") ||
		strings.Contains(name, `\`) ||
		strings.Contains(name, "..") ||
		filepath.IsAbs(name) ||
		name == "." ||
		filepath.Base(name) != name {
		return "", errors.New("path traversal or directory separator is not allowed in filename")
	}

	if filepath.Ext(name) == "" && defaultExt != "" {
		name += defaultExt
	}
	return name, nil
}

func sanitizeBlackholeTitle(title string) string {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|', '\x00':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), ". ")
	out = strings.ReplaceAll(out, "..", "_")
	return out
}

func isDirectChild(parentDir, targetPath string) bool {
	cleanParent := filepath.Clean(parentDir)
	cleanTarget := filepath.Clean(targetPath)
	rel, err := filepath.Rel(cleanParent, cleanTarget)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.Contains(rel, string(filepath.Separator)) || strings.HasPrefix(rel, "..") {
		return false
	}
	return true
}

func writeFileAtomic(dst string, data []byte) error {
	tmp := dst + blackholeTempSuffix
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp) //nolint:forbidigo // its own temp file in the drop folder (Folder)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil { //nolint:forbidigo // publishes its own temp file in the drop folder (Folder)
		return err
	}
	cleanup = false
	return nil
}

func blackholeEntryID(name string) string {
	sum := sha256.Sum256([]byte("blackhole:" + name))
	return "bh_" + hex.EncodeToString(sum[:12])
}

func (c *blackholeClient) GetItems(ctx context.Context) ([]DownloadItem, error) {
	return c.GetItemsForCategories(ctx, c.categories.configuredCategories())
}

func (c *blackholeClient) GetItemsForCategories(_ context.Context, categories []string) ([]DownloadItem, error) {
	watch := strings.TrimSpace(c.settings.WatchFolder)
	if watch == "" {
		return nil, nil
	}
	cleanWatch := filepath.Clean(watch)
	if err := ensureDir(cleanWatch); err != nil {
		return nil, c.scrubber.wrap(ErrInvalidConfig, "blackhole watch folder %q: %s", cleanWatch, err.Error())
	}

	cats := normalizeCategories(categories)
	if len(cats) == 0 {
		cats = c.categories.configuredCategories()
	}
	if len(cats) == 0 || containsWildcardCategory(cats) {
		return c.scanWatchDir(cleanWatch, "")
	}

	entries, err := os.ReadDir(cleanWatch)
	if err != nil {
		return nil, c.scrubber.wrapErr(ErrRequestFailed, "read blackhole watch folder", err)
	}

	var items []DownloadItem
	for _, entry := range entries {
		if !entry.IsDir() || isBlackholeIgnoredEntry(entry.Name()) {
			continue
		}
		if !categoryMatches(cats, entry.Name()) {
			continue
		}
		catDir := filepath.Join(cleanWatch, entry.Name())
		subItems, err := c.scanWatchDir(catDir, entry.Name())
		if err != nil {
			return nil, err
		}
		items = append(items, subItems...)
	}
	return items, nil
}

func (c *blackholeClient) scanWatchDir(dir, category string) ([]DownloadItem, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, c.scrubber.wrapErr(ErrRequestFailed, "read blackhole watch folder", err)
	}

	items := make([]DownloadItem, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if isBlackholeIgnoredEntry(name) {
			continue
		}

		fullPath := filepath.Join(dir, name)
		info, infoErr := entry.Info()
		if errors.Is(infoErr, fs.ErrNotExist) {
			// Gone since the folder was read.
			continue
		}
		// A folder a downloader is still writing to, or one that cannot be
		// read through, as a delete that failed part-way leaves it, is
		// listed as downloading, not left out: an item missing from the
		// listing is one that is gone, which a removal or a poll may take
		// as removed.
		partial := infoErr != nil || entry.IsDir() && dirHasPartialMarker(fullPath)
		var size int64
		if infoErr == nil {
			var sizeErr error
			if size, sizeErr = computeEntrySize(fullPath, info); sizeErr != nil {
				partial = true
			}
		}

		title := name
		if !entry.IsDir() {
			title = strings.TrimSuffix(name, filepath.Ext(name))
		}
		var added *time.Time
		if info != nil {
			modTime := info.ModTime().UTC()
			added = &modTime
		}

		entryRel := name
		if category != "" {
			entryRel = category + "/" + name
		}

		items = append(items, DownloadItem{
			DownloadID:   blackholeEntryID(entryRel),
			Title:        title,
			Category:     category,
			Protocol:     c.settings.Protocol,
			TotalSize:    size,
			OutputPath:   fullPath,
			Status:       ItemStatusCompleted,
			CanMoveFiles: !c.settings.ReadOnly,
			CanBeRemoved: !c.settings.ReadOnly,
			AddedAt:      added,
		})
		if partial {
			// How far a downloader is, the folder does not say: none of it
			// counts as done.
			it := &items[len(items)-1]
			it.Status, it.CanMoveFiles, it.RemainingSize = ItemStatusDownloading, false, it.TotalSize
		}
	}

	return items, nil
}

func isBlackholeIgnoredEntry(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(name)
	for _, suffix := range blackholePartialSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func dirHasPartialMarker(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		lower := strings.ToLower(d.Name())
		for _, suffix := range blackholePartialSuffixes {
			if strings.HasSuffix(lower, suffix) {
				found = true
				return fs.SkipAll
			}
		}
		return nil
	})
	return found
}

func computeEntrySize(path string, info fs.FileInfo) (int64, error) {
	if !info.IsDir() {
		return info.Size(), nil
	}
	var total int64
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		fi, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		total += fi.Size()
		return nil
	})
	return total, err
}

func (c *blackholeClient) RemoveItem(_ context.Context, downloadID string, deleteData bool) error {
	if c.settings.ReadOnly {
		return c.scrubber.wrap(ErrReadOnly, "cannot remove item from read-only blackhole client")
	}
	if !deleteData {
		return nil
	}

	id := strings.TrimSpace(downloadID)
	if id == "" {
		return c.scrubber.wrap(ErrInvalidConfig, "downloadID must not be empty")
	}

	watch := strings.TrimSpace(c.settings.WatchFolder)
	if watch == "" {
		return c.scrubber.wrap(ErrInvalidConfig, "blackhole watch folder is not configured")
	}
	cleanWatch := filepath.Clean(watch)
	if err := ensureDir(cleanWatch); err != nil {
		return c.scrubber.wrap(ErrInvalidConfig, "blackhole watch folder %q: %s", cleanWatch, err.Error())
	}

	resolvedWatch, err := filepath.EvalSymlinks(cleanWatch)
	if err != nil {
		return c.scrubber.wrapErr(ErrRequestFailed, "resolve blackhole watch folder", err)
	}

	target, err := removalTarget(resolvedWatch, id)
	switch {
	case errors.Is(err, errTargetEscapes):
		return c.scrubber.wrap(ErrInvalidConfig, "target path escapes blackhole watch folder")
	case err != nil:
		return c.scrubber.wrapErr(ErrRequestFailed, "read blackhole watch folder", err)
	case target == "":
		return c.scrubber.wrap(ErrNotFound, "blackhole item %q not found", id)
	}
	if !targetReady(target) {
		return c.scrubber.wrap(ErrItemNotReady, "blackhole item %q is being written to again", id)
	}
	if err := os.RemoveAll(target); err != nil { //nolint:forbidigo // the watch folder is the blackhole client's own; the scheduler refuses one overlapping a library root (CheckRemovalOutsideRoots)
		return c.scrubber.wrapErr(ErrRequestFailed, "remove blackhole item", err)
	}
	return nil
}

// errTargetEscapes is a removal target outside the watch folder.
var errTargetEscapes = errors.New("target path escapes blackhole watch folder")

// removalTarget is the entry of the watch folder at resolvedWatch that
// removing the item id deletes: a direct child named for id, or one in a
// category folder. "" when there is none; an unreadable category folder
// holds none.
func removalTarget(resolvedWatch, id string) (string, error) {
	entries, err := os.ReadDir(resolvedWatch)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		name := entry.Name()
		if blackholeEntryID(name) == id || name == id {
			target := filepath.Join(resolvedWatch, name)
			if !isDirectChild(resolvedWatch, target) {
				return "", errTargetEscapes
			}
			return target, nil
		}
		if !entry.IsDir() || isBlackholeIgnoredEntry(name) {
			continue
		}
		catDir := filepath.Join(resolvedWatch, name)
		if !isDirectChild(resolvedWatch, catDir) {
			continue
		}
		subEntries, subErr := os.ReadDir(catDir)
		if subErr != nil {
			continue
		}
		for _, sub := range subEntries {
			subName := sub.Name()
			if blackholeEntryID(name+"/"+subName) != id {
				continue
			}
			target := filepath.Join(catDir, subName)
			if !isDirectChild(catDir, target) {
				return "", errTargetEscapes
			}
			return target, nil
		}
	}
	return "", nil
}

func (c *blackholeClient) MarkItemAsImported(_ context.Context, _ string) error {
	return nil
}

var (
	_ Client              = (*blackholeClient)(nil)
	_ MediaCategoryClient = (*blackholeClient)(nil)
)

// targetReady reports whether the watch folder entry at target is a ready
// item: one the listing shows completed. An entry it leaves out, or lists
// as downloading because it is written to again or cannot be read through,
// is not removed.
func targetReady(target string) bool {
	if isBlackholeIgnoredEntry(filepath.Base(target)) || dirHasPartialMarker(target) {
		return false
	}
	info, err := os.Lstat(target)
	if err != nil {
		return false
	}
	_, err = computeEntrySize(target, info)
	return err == nil
}

// CheckRemovalReady refuses, with ErrItemNotReady, removing the item
// downloadID from a client that deletes its items' files itself while the
// item is not ready: a blackhole's folder a downloader writes to again.
// Checked before a removal records anything, so one refused records
// nothing; RemoveItem checks again just before it deletes.
func CheckRemovalReady(cfg domain.DownloadClientConfig, downloadID string) error {
	if !RemovesFilesItself(cfg) {
		return nil
	}
	s, ok := extractBlackholeSettings(cfg.Settings)
	if !ok {
		return fmt.Errorf("%w: invalid blackhole settings", ErrInvalidConfig)
	}
	if strings.TrimSpace(s.WatchFolder) == "" {
		return nil
	}
	watch, err := filepath.EvalSymlinks(filepath.Clean(strings.TrimSpace(s.WatchFolder)))
	if err != nil {
		return fmt.Errorf("%w: resolve blackhole watch folder: %w", ErrRequestFailed, err)
	}
	target, err := removalTarget(watch, strings.TrimSpace(downloadID))
	if err != nil {
		return fmt.Errorf("%w: read blackhole watch folder: %w", ErrRequestFailed, err)
	}
	if target == "" {
		// No such item: RemoveItem reports it not found.
		return nil
	}
	if !targetReady(target) {
		return fmt.Errorf("%w: blackhole item %q is being written to again", ErrItemNotReady, downloadID)
	}
	return nil
}
