package library

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"syscall"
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
	if reason, err := d.holdable(target); err != nil || reason != "" {
		return refusal(target, reason, err)
	}
	roots := append(slices.Clone(d.roots), root)
	var opts []fsjournal.OpOption
	bin, err := d.bin()
	if err != nil {
		return err
	}
	if bin != "" {
		// Where the bin is, and where the journal would put the files in
		// it, is checked before the bin is made.
		realBin, err := resolveWithMissingTail(bin)
		if err != nil {
			return fmt.Errorf("resolve recycle bin %q: %w", bin, err)
		}
		dest, reason, err := d.recyclePlace(bin, realBin, root, target)
		if err != nil || reason != "" {
			return refusal(target, reason, err)
		}
		// The journal never creates a root; make the bin durable first.
		if err := importer.MkdirAllSynced(d.fs, bin); err != nil {
			return fmt.Errorf("create recycle bin: %w", err)
		}
		if reason, err := d.recyclable(bin, dest, target); err != nil || reason != "" {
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
		pending, kept := pendingCleanup(err), errors.Is(err, errKept)
		if pending {
			slog.WarnContext(ctx, "deleted from the catalog; removing its files from disk waits for recovery",
				slog.String("path", target), slog.Any("error", err))
		}
		switch {
		case pending && kept:
			return fmt.Errorf("%w: kept part of %q; removing the rest waits for recovery: %w", ErrDeleteUnfinished, target, err)
		case kept:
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

// recyclePlace returns where in the recycle bin the journal would put
// target, resolved as realBin is, or why it could not go there: the bin
// is the root itself, which names each file as it is, or inside the
// media's folder, where a rescan would catalog it again; or the journal,
// which names a file by the longest root holding it, the bin included,
// would put it in the folder being deleted.
func (d deletion) recyclePlace(bin, realBin, root, target string) (string, string, error) {
	if realBin == root {
		return "", fmt.Sprintf("the recycle bin %q is the root folder %q", bin, root), nil
	}
	media := target
	if !d.folder && d.media != "" {
		var err error
		if media, err = filepath.EvalSymlinks(d.media); errors.Is(err, fs.ErrNotExist) {
			media = ""
		} else if err != nil {
			return "", "", err
		}
	}
	// A bind mount or a case alias names a folder by another spelling, so
	// the folders are compared on disk too.
	if media != "" && (within(realBin, media) || withinOnDisk(realBin, media)) {
		return "", fmt.Sprintf("the recycle bin %q is inside %q, which a rescan would catalog again", bin, media), nil
	}
	base := root
	for _, r := range append(slices.Clone(d.roots), realBin) {
		if real, err := filepath.EvalSymlinks(r); err == nil {
			r = real
		} else if r != realBin {
			continue
		}
		if within(target, r) && len(r) > len(base) {
			base = r
		}
	}
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return "", "", err
	}
	dest := filepath.Join(realBin, rel)
	if within(dest, target) || withinOnDisk(dest, target) || media != "" && (within(dest, media) || withinOnDisk(dest, media)) {
		return "", fmt.Sprintf("the recycle bin %q would keep %q inside the folder being deleted", bin, target), nil
	}
	// A bind mount of a folder below the media's folder shares no
	// ancestor with it: the bin's folders are compared with every folder
	// of the tree, for the bin itself and, in a folder's delete, for the
	// bin folder each of its files goes to.
	tree := media
	if tree == "" {
		tree = target
	}
	folders, err := treeFolders(tree)
	if err != nil {
		return "", "", err
	}
	parents := []string{dest}
	if d.folder {
		seen := map[string]bool{}
		err := filepath.WalkDir(target, func(p string, e fs.DirEntry, err error) error {
			if err != nil || !e.Type().IsRegular() {
				return err
			}
			sub, err := filepath.Rel(target, filepath.Dir(p))
			if err != nil {
				return err
			}
			if parent := filepath.Join(dest, sub); !seen[parent] {
				seen[parent] = true
				parents = append(parents, parent)
			}
			return nil
		})
		if err != nil {
			return "", "", err
		}
	}
	for _, parent := range parents {
		if inside := folders.entered(parent); inside != "" {
			return "", fmt.Sprintf("the recycle bin %q is the folder %q of the media being deleted", bin, inside), nil
		}
	}
	return dest, "", nil
}

// statDir describes the folder at path, following symlinks. Tests replace
// it to make one folder another's alias, as a bind mount does.
var statDir = os.Stat

// dirID is a folder's identity on disk.
type dirID struct{ dev, ino uint64 }

func dirIDOf(info os.FileInfo) (dirID, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return dirID{}, false
	}
	return dirID{dev: uint64(st.Dev), ino: st.Ino}, true //nolint:unconvert // Dev is int32 on darwin
}

// treeIndex holds the folders of a media's tree by their identity on disk,
// and the folders outside it already looked up.
type treeIndex struct {
	byID    map[dirID]string
	outside map[string]bool
}

// treeFolders indexes every folder of the tree at root by its identity.
func treeFolders(root string) (*treeIndex, error) {
	folders := &treeIndex{byID: map[dirID]string{}, outside: map[string]bool{}}
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p == root {
				return filepath.SkipAll
			}
			if p != root && errors.Is(err, fs.ErrPermission) {
				// A folder the service cannot list, such as a NAS's
				// thumbnail folder, cannot hold a bin it can write and
				// flush; it does not stop the delete of one file.
				return filepath.SkipDir
			}
			return err
		}
		if !e.IsDir() {
			return nil
		}
		info, err := statDir(p)
		if err != nil {
			return err
		}
		id, ok := dirIDOf(info)
		if !ok {
			return fmt.Errorf("folder %q has no identity to compare", p)
		}
		folders.byID[id] = p
		return nil
	})
	return folders, err
}

// entered returns the folder of the tree that path, or an existing folder
// above it, is on disk, or "" when none is. Each folder is looked up once:
// one found outside the tree ends the walk for every path below it.
func (folders *treeIndex) entered(path string) string {
	if len(folders.byID) == 0 {
		return ""
	}
	var walked []string
	defer func() {
		for _, p := range walked {
			folders.outside[p] = true
		}
	}()
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		if folders.outside[p] {
			return ""
		}
		if info, err := statDir(p); err == nil && info.IsDir() {
			if id, ok := dirIDOf(info); ok {
				if inside, ok := folders.byID[id]; ok {
					walked = nil
					return inside
				}
			}
		}
		walked = append(walked, p)
		if filepath.Dir(p) == p {
			return ""
		}
	}
}

// recyclable returns why the files of target could not reach dest in the
// recycle bin once the catalog forgets them, or "": a file the service
// cannot read to verify or copy; a folder in the bin a file goes to that
// the service cannot add to and flush; where a file is copied because the
// bin folder it goes to is on another mount, too little room on that mount
// for the copies it gets; or too few inodes for the copies, the folders
// the bin lacks and, on the source's filesystem, the hold folder standing
// while they are made.
func (d deletion) recyclable(bin, dest, target string) (string, error) {
	srcInfo, err := os.Lstat(filepath.Dir(target))
	if err != nil {
		return "", err
	}
	sameMount, err := sameMountAs(filepath.Dir(target), srcInfo)
	if err != nil {
		return "", err
	}
	srcVol, err := volumeOf(filepath.Dir(target))
	if err != nil {
		return "", err
	}
	// The bin folder each file goes to, by its nearest existing folder:
	// the volume it is on, when a copy goes there.
	type place struct {
		reason string
		vol    *volume
	}
	places := make(map[string]place)
	need := make(map[uint64]uint64)
	inodes := make(map[uint64]uint64)
	vols := make(map[uint64]volume)
	added := make(map[string]bool)
	placeOf := func(dir string) (place, error) {
		if p, ok := places[dir]; ok {
			return p, nil
		}
		existing, reason := writableTowards(dir)
		p := place{reason: reason}
		if reason == "" {
			info, err := os.Lstat(existing)
			if err != nil {
				return place{}, err
			}
			same, err := sameMount(existing, info)
			if err != nil {
				return place{}, err
			}
			vol, err := volumeOf(existing)
			if err != nil {
				return place{}, err
			}
			if !same || vol.dev != srcVol.dev {
				p.vol = &vol
			}
			// A rename adds the folders the bin lacks as a copy does.
			vols[vol.dev] = vol
			for d := dir; d != existing && !added[d]; d = filepath.Dir(d) {
				added[d] = true
				inodes[vol.dev]++
			}
		}
		places[dir] = p
		return p, nil
	}
	reason := ""
	err = filepath.WalkDir(target, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			// Only files go to the bin; the journal removes folders.
			return err
		}
		sub, err := filepath.Rel(target, path)
		if err != nil {
			return err
		}
		p, err := placeOf(filepath.Dir(filepath.Join(dest, sub)))
		if err != nil {
			return err
		}
		if reason = p.reason; reason != "" {
			return filepath.SkipAll
		}
		if unix.Faccessat(unix.AT_FDCWD, path, unix.R_OK, unix.AT_EACCESS) != nil {
			reason = fmt.Sprintf("cannot read %q to recycle it", path)
			return filepath.SkipAll
		}
		if p.vol != nil {
			info, err := e.Info()
			if err != nil {
				return err
			}
			need[p.vol.dev] += uint64(info.Size()) //nolint:gosec // a file size is never negative
			inodes[p.vol.dev]++
		}
		return nil
	})
	if err != nil || reason != "" {
		return reason, err
	}
	if inodes[srcVol.dev] > 0 {
		// The hold folder of the file being recycled stands while the bin
		// takes the rest; holdable counted it alone.
		if _, ok := vols[srcVol.dev]; !ok {
			vols[srcVol.dev] = srcVol
		}
		inodes[srcVol.dev]++
	}
	for dev, n := range need {
		if n > vols[dev].avail {
			return fmt.Sprintf("the recycle bin %q has %d bytes free, not the %d its copy needs", bin, vols[dev].avail, n), nil
		}
	}
	for dev, n := range inodes {
		// A filesystem that allocates inodes as it goes reports none at all.
		if v := vols[dev]; v.files > 0 && n > v.freeFiles {
			return fmt.Sprintf("the recycle bin %q has %d free inodes, not the %d its copy needs", bin, v.freeFiles, n), nil
		}
	}
	return "", nil
}

// sameMountAs tells whether entries are on the mount of a directory, so
// a rename into the bin does not cross mounts. Tests replace it.
var sameMountAs fsjournal.MountCheck = fsjournal.SameMount

// writableTowards returns the nearest existing folder of dir, and why the
// service could not create dir or add entries to it: that folder must be
// one it can write and search, and read, which flushing it takes.
func writableTowards(dir string) (string, string) {
	for d := dir; ; d = filepath.Dir(d) {
		info, err := os.Stat(d)
		if err == nil {
			if !info.IsDir() {
				return d, fmt.Sprintf("%q in the recycle bin is not a folder", d)
			}
			if unix.Faccessat(unix.AT_FDCWD, d, unix.R_OK|unix.W_OK|unix.X_OK, unix.AT_EACCESS) != nil {
				return d, fmt.Sprintf("cannot add to %q in the recycle bin without read, write and search access to it", d)
			}
			return d, ""
		}
		if filepath.Dir(d) == d {
			return d, fmt.Sprintf("no folder of %q exists", dir)
		}
	}
}

// holdable returns why the journal could not make the hold folder a file
// of target goes through: its filesystem has no free inodes. A tree of
// folders alone needs no hold; the journal removes each folder in place.
func (d deletion) holdable(target string) (string, error) {
	if d.folder {
		hasFile := false
		err := filepath.WalkDir(target, func(_ string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !e.IsDir() {
				hasFile = true
				return filepath.SkipAll
			}
			return nil
		})
		if err != nil || !hasFile {
			return "", err
		}
	}
	dir := filepath.Dir(target)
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
		avail:     availBytes(&sfs),
		files:     sfs.Files,
		freeFiles: sfs.Ffree,
	}, nil
}

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel) || rel == "."
}

// recycleBin resolves a configured recycle bin, "" when none is set, as
// imports do (importer.AbsUncleaned).
func recycleBin(bin string, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return importer.AbsUncleaned(bin), nil
}

// resolveWithMissingTail resolves the symlinks of path's deepest existing
// ancestor and joins the part that does not exist yet.
func resolveWithMissingTail(path string) (string, error) {
	path = filepath.Clean(path)
	var missing []string
	for existing := path; ; existing = filepath.Dir(existing) {
		real, err := filepath.EvalSymlinks(existing)
		if err == nil {
			return filepath.Join(append([]string{real}, missing...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(existing) == existing {
			return "", err
		}
		missing = append([]string{filepath.Base(existing)}, missing...)
	}
}
