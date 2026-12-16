package library

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/importer"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// ErrDeleteUnfinished means a delete committed its catalog change, so the
// record is gone, but did not finish on disk: the journal kept a file it
// refused to change, or the rest of the removal waits for recovery.
var ErrDeleteUnfinished = errors.New("deleted from the catalog, but not yet from disk")

// deletion is a catalog change and the file, or the folder when folder is
// set, it deletes from disk: target, below one of roots, moved into the bin
// bin resolves to when there is one.
type deletion struct {
	st    *store.Store
	fs    fsjournal.FS
	clock func() time.Time
	lock  *fsjournal.MediaLock
	roots []string
	// bin resolves the recycle bin, "" for none. It is read only when the
	// target exists, so a bad setting never blocks forgetting a file that
	// is already gone.
	bin func() (string, error)
	// media is the media's folder, which a rescan walks; the bin must not
	// be in it. A folder delete's target is its media folder.
	media  string
	target string
	folder bool
	commit func(q *sqlc.Queries) error
}

// run commits the catalog change first, in a journal group, and deletes
// target once that commit lands, so a crash never leaves a catalogued file
// missing; recovery finishes a delete the commit started. A folder goes
// file by file, then its directories, deepest first. A target already gone
// is only committed. Before the commit it refuses a target outside roots,
// whatever the bin holds, one the service could not remove, and a recycle
// it could not finish. Once committed, the delete has happened: a cleanup
// that could not finish, or a file the journal refused to move, is
// reported as ErrDeleteUnfinished.
func (d deletion) run(ctx context.Context) error {
	info, err := os.Lstat(d.target)
	if errors.Is(err, fs.ErrNotExist) {
		return d.st.WithDurableTx(ctx, d.commit)
	} else if err != nil {
		return fmt.Errorf("delete %q: %w", d.target, err)
	}
	switch {
	case d.folder && !info.IsDir():
		return fmt.Errorf("refusing to delete %q: it is not a folder", d.target)
	case !d.folder && !info.Mode().IsRegular():
		return fmt.Errorf("refusing to delete %q: it is not a regular file", d.target)
	}
	// The journal walks paths without following symlinks: it gets the
	// target as its parent folders resolve, once they are proven inside a
	// root. Lstat above already refused a symlink as the target itself.
	target, root, err := importer.EnsureContainedInAny(d.roots, d.target)
	if err != nil {
		return fmt.Errorf("delete %q: %w", d.target, err)
	}
	if reason, err := fsjournal.Unremovable(target, fsjournal.SameMount); err != nil {
		return fmt.Errorf("delete %q: %w", target, err)
	} else if reason != "" {
		return fmt.Errorf("refusing to delete %q: %s", target, reason)
	}
	if reason, err := holdable(filepath.Dir(target)); err != nil || reason != "" {
		return refusal(target, reason, err)
	}
	roots := append(d.roots[:len(d.roots):len(d.roots)], root)
	var opts []fsjournal.OpOption
	bin, err := d.bin()
	if err != nil {
		return err
	}
	if bin != "" {
		// The journal never creates a root; make the bin durable first.
		if err := importer.MkdirAllSynced(d.fs, bin); err != nil {
			return fmt.Errorf("create recycle bin: %w", err)
		}
		if reason, err := d.recyclable(bin, root, target); err != nil || reason != "" {
			return refusal(target, reason, err)
		}
		opts = append(opts, fsjournal.RecycleTo(bin))
		roots = append(roots, bin)
	}
	j := fsjournal.New(d.st, d.fs, fsjournal.WithRoots(roots...), fsjournal.WithClock(d.clock))
	committed, err := runGroup(ctx, j, d.lock, d.commit, func(g *fsjournal.Group) (func() error, error) {
		if !d.folder {
			g.Remove(target, opts...)
			return nil, nil
		}
		return nil, planTreeRemoval(g, target, opts)
	})
	var catalogErr catalogError
	switch {
	case committed && err != nil:
		if pendingCleanup(err) {
			slog.WarnContext(ctx, "deleted from the catalog; removing its files from disk waits for recovery",
				slog.String("path", target), slog.Any("error", err))
		}
		if errors.Is(err, errKept) {
			return fmt.Errorf("%w: kept %q: %w", ErrDeleteUnfinished, target, err)
		}
		return fmt.Errorf("%w: removing %q waits for recovery: %w", ErrDeleteUnfinished, target, err)
	case committed:
		return nil
	case errors.As(err, &catalogErr) && !errors.Is(err, errRollbackUnresolved):
		return catalogErr.err
	default:
		return err
	}
}

// pendingCleanup reports whether a committed group's error leaves part of
// its cleanup to recovery: anything but the journal's final refusals.
func pendingCleanup(err error) bool {
	if !errors.Is(err, errKept) {
		return true
	}
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &joined) {
		return false
	}
	for _, e := range joined.Unwrap() {
		if e != nil && !errors.Is(e, errKept) {
			return true
		}
	}
	return false
}

func refusal(target, reason string, err error) error {
	if err != nil {
		return fmt.Errorf("delete %q: %w", target, err)
	}
	return fmt.Errorf("refusing to delete %q: %s", target, reason)
}

// planTreeRemoval adds the removal of every file below root to g, then of
// each directory, root last. It refuses a tree holding anything but
// regular files and directories, which the journal cannot verify.
func planTreeRemoval(g *fsjournal.Group, root string, opts []fsjournal.OpOption) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir():
			dirs = append(dirs, path)
		case d.Type().IsRegular():
			g.Remove(path, opts...)
		default:
			return fmt.Errorf("refusing to delete %q: %q is not a regular file", root, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		g.RemoveDir(dirs[i])
	}
	return nil
}

// recyclable returns why the files of target, below root, could not reach
// the recycle bin once the catalog forgets them, or "": the bin is the root
// itself, which names each file as it is, or inside the media's folder,
// where a rescan would catalog them again; a file the service cannot read
// to verify or copy; a folder in the bin the service cannot add to; or,
// across filesystems, a bin without room for a copy of every file.
func (d deletion) recyclable(bin, root, target string) (string, error) {
	realBin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return "", err
	}
	if realBin == root {
		return fmt.Sprintf("the recycle bin %q is the root folder %q", bin, root), nil
	}
	media := target
	if !d.folder && d.media != "" {
		if media, err = filepath.EvalSymlinks(d.media); errors.Is(err, fs.ErrNotExist) {
			media = ""
		} else if err != nil {
			return "", err
		}
	}
	if media != "" && within(realBin, media) {
		return fmt.Sprintf("the recycle bin %q is inside %q, which a rescan would catalog again", bin, media), nil
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", err
	}
	binVol, err := volumeOf(realBin)
	if err != nil {
		return "", err
	}
	srcVol, err := volumeOf(filepath.Dir(target))
	if err != nil {
		return "", err
	}
	var need uint64
	reason := ""
	err = filepath.WalkDir(target, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		sub, err := filepath.Rel(target, path)
		if err != nil {
			return err
		}
		dest := filepath.Join(realBin, rel, sub)
		if e.IsDir() {
			if reason = writableTowards(dest); reason != "" {
				return filepath.SkipAll
			}
			return nil
		}
		if !d.folder {
			if reason = writableTowards(filepath.Dir(dest)); reason != "" {
				return filepath.SkipAll
			}
		}
		if unix.Access(path, unix.R_OK) != nil {
			reason = fmt.Sprintf("cannot read %q to recycle it", path)
			return filepath.SkipAll
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		need += uint64(info.Size())
		return nil
	})
	if err != nil || reason != "" {
		return reason, err
	}
	if binVol.dev != srcVol.dev && need > binVol.avail {
		return fmt.Sprintf("the recycle bin %q has %d bytes free, not the %d its copy needs", bin, binVol.avail, need), nil
	}
	return "", nil
}

// writableTowards returns why the service could not create dir, or add
// entries to it: its nearest existing folder must be one it can write and
// search.
func writableTowards(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		info, err := os.Stat(d)
		if err == nil {
			if !info.IsDir() {
				return fmt.Sprintf("%q in the recycle bin is not a folder", d)
			}
			if unix.Access(d, unix.W_OK|unix.X_OK) != nil {
				return fmt.Sprintf("cannot add to %q in the recycle bin without write and search access to it", d)
			}
			return ""
		}
		if filepath.Dir(d) == d {
			return fmt.Sprintf("no folder of %q exists", dir)
		}
	}
}

// holdable returns why the journal could not make a hold folder in dir:
// its filesystem has no free inodes.
func holdable(dir string) (string, error) {
	vol, err := volumeOf(dir)
	if err != nil {
		return "", err
	}
	// A filesystem that allocates inodes as it goes reports none at all.
	if vol.files > 0 && vol.freeFiles == 0 {
		return fmt.Sprintf("the filesystem of %q has no free inodes", dir), nil
	}
	return "", nil
}

// volume is what a delete needs to know of the filesystem holding a path.
type volume struct {
	dev              uint64
	avail            uint64
	files, freeFiles uint64
}

// volumeOf returns the filesystem of the existing path. Tests replace it.
var volumeOf = func(path string) (volume, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return volume{}, fmt.Errorf("stat %q: %w", path, err)
	}
	var sfs unix.Statfs_t
	if err := unix.Statfs(path, &sfs); err != nil {
		return volume{}, fmt.Errorf("statfs %q: %w", path, err)
	}
	return volume{
		dev:       uint64(st.Dev), //nolint:gosec,unconvert // a device number is never negative; its type differs per OS
		avail:     sfs.Bavail * uint64(sfs.Bsize), //nolint:gosec,unconvert // a block size is never negative; its type differs per OS
		files:     sfs.Files,
		freeFiles: sfs.Ffree,
	}, nil
}

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel) || rel == "."
}

// recycleBin resolves a configured recycle bin, "" when none is set. A
// relative bin is below the working directory, as imports have always
// taken it; it is joined without cleaning, so a parent step in it is still
// refused rather than resolved lexically.
func recycleBin(bin string, err error) (string, error) {
	if err != nil || bin == "" || filepath.IsAbs(bin) {
		return bin, err
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve recycle bin %q: %w", bin, err)
	}
	return wd + string(filepath.Separator) + bin, nil
}
