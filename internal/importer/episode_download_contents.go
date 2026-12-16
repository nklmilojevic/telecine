package importer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// keptInDownload fails while root still holds a file whose removal the
// journal refused for the series: the file there is not what the import
// placed, so deleting the download would lose it. A hold always counts. A
// file at a refused source no longer counts once it is proven to be what an
// import took: the source of a committed placement that still holds the
// placed content, or a hard link of an installed video the attempt's
// receipts verified. A group that rolled back refused nothing, and a later
// download may reuse the path; either way such a file is accounted for.
func keptInDownload(ctx context.Context, q *sqlc.Queries, seriesID int64, root string, installed []string) error {
	refused, err := fsjournal.RefusedSourceRemovals(ctx, q, fsjournal.Series(seriesID))
	if err != nil {
		return fmt.Errorf("list refused source removals: %w", err)
	}
	root = filepath.Clean(root)
	var placed []fsjournal.ImportedSource
	for _, r := range refused {
		for _, p := range []string{r.Src, r.Hold} {
			if p == "" || (p != root && !isWithinDir(root, p)) {
				continue
			}
			info, err := os.Lstat(p)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
			if p == r.Src {
				if placed == nil {
					if placed, err = fsjournal.ImportedSources(ctx, q, fsjournal.Series(seriesID)); err != nil {
						return fmt.Errorf("list committed imports: %w", err)
					}
				}
				imported, err := takenByImport(ctx, p, info, placed, installed)
				if err != nil {
					return err
				}
				if imported {
					continue
				}
			}
			return fmt.Errorf("%q was kept in the download because it was not proven to be the imported file", p)
		}
	}
	return nil
}

// takenByImport reports whether the download file at path is proven to be
// what an import took.
func takenByImport(ctx context.Context, path string, info fs.FileInfo, placed []fsjournal.ImportedSource, installed []string) (bool, error) {
	for _, dest := range installed {
		if dinfo, err := os.Lstat(dest); err == nil && dinfo.Mode().IsRegular() && os.SameFile(info, dinfo) {
			return true, nil
		}
	}
	for _, p := range placed {
		if p.Src != path || !p.SrcID.Describes(info) {
			continue
		}
		if ok, err := stillPlacedContent(ctx, p, path, info); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// sourceVideoInventory lists every video file under root, which may itself be a file.
func sourceVideoInventory(root string) (map[string]os.FileInfo, error) {
	videos := make(map[string]os.FileInfo)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || !IsVideoFile(path) {
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		videos[filepath.Clean(path)] = info
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list videos in %q: %w", root, err)
	}
	return videos, nil
}

// recordSourceInventory identifies every video under root by content.
func recordSourceInventory(ctx context.Context, root string) (map[string]fileIdentity, error) {
	videos, err := sourceVideoInventory(root)
	if err != nil {
		return nil, err
	}
	inventory := make(map[string]fileIdentity, len(videos))
	for path, info := range videos {
		id, err := captureFileIdentityFromSnapshot(ctx, path, info)
		if err != nil {
			return nil, err
		}
		inventory[path] = id
	}
	return inventory, nil
}

// videoProofs remembers bindings verified during one series-locked operation,
// so a proof does not rehash the same video twice.
type videoProofs map[string]struct{}

func (p videoProofs) verify(ctx context.Context, st *store.Store, seriesDir string, v *episodeVideoBinding) error {
	if v == nil {
		return errVideoUnbound
	}
	key := fmt.Sprintf("%s\x00%d\x00%d\x00%v\x00%s\x00%+v\x00%v", filepath.Clean(seriesDir), v.SeriesID, v.FileID, v.EpisodeIDs, v.Destination, v.Identity, v.placed)
	if _, ok := p[key]; ok {
		return nil
	}
	if err := v.verify(ctx, st, seriesDir); err != nil {
		return err
	}
	if p != nil {
		p[key] = struct{}{}
	}
	return nil
}

type episodeVideoBinding struct {
	SeriesID    int64        `json:"seriesId"`
	FileID      int64        `json:"fileId"`
	EpisodeIDs  []int64      `json:"episodeIds"`
	Destination string       `json:"destination"`
	Identity    fileIdentity `json:"identity"`
	// placed is set for a video a job's file journal group placed: its
	// identity is the journal's, which pins a linked file by its inode,
	// size and mtime and carries a digest only for a copy.
	placed bool
}

func (v *episodeVideoBinding) verify(ctx context.Context, st *store.Store, seriesDir string) error {
	if v == nil || v.SeriesID <= 0 || v.FileID <= 0 || len(v.EpisodeIDs) == 0 {
		return errVideoUnbound
	}
	q := st.ReadQueries()
	file, err := q.GetEpisodeFile(ctx, v.FileID)
	if errors.Is(err, sql.ErrNoRows) {
		return errVideoUnbound
	}
	if err != nil {
		return err
	}
	path, err := storedRowPathChecked(file.Path, file.RelativePath, seriesDir)
	if err != nil {
		return err
	}
	if file.SeriesID != v.SeriesID || path != v.Destination {
		return errVideoUnbound
	}
	for _, episodeID := range v.EpisodeIDs {
		ep, err := q.GetEpisode(ctx, episodeID)
		if errors.Is(err, sql.ErrNoRows) {
			return errVideoUnbound
		}
		if err != nil {
			return err
		}
		if ep.SeriesID != v.SeriesID || !ep.EpisodeFileID.Valid || ep.EpisodeFileID.Int64 != file.ID {
			return fmt.Errorf("%w: episode link changed for %d", errVideoUnbound, episodeID)
		}
	}
	path, err = ensureContainedNonSymlinkLeaf(seriesDir, path)
	if err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	matches := false
	if v.placed && v.Identity.ContentHash == "" {
		matches = fsjournal.Identity(v.Identity).Describes(info)
	} else if matches, err = v.Identity.matchesFile(ctx, path, info); err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("%w: installed video %q changed", errVideoUnbound, path)
	}
	return nil
}
