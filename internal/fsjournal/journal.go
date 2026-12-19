package fsjournal

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// Kind is the kind of one journaled filesystem step.
type Kind string

const (
	// KindPlace creates dst from src by hard link or copy. src is untouched.
	KindPlace Kind = "place"
	// KindRename renames a file within the filesystem, without replacing.
	KindRename Kind = "rename"
	// KindMoveDir renames a directory within the filesystem, without replacing.
	KindMoveDir Kind = "move_dir"
	// KindRetire deletes a superseded library file once its keeper is verified.
	KindRetire Kind = "retire"
	// KindRemoveSource deletes a download source once its keeper is verified.
	KindRemoveSource Kind = "remove_source"
	// KindRemove deletes a file that nothing supersedes.
	KindRemove Kind = "remove"
	// KindMakeDir creates a directory. Place, Rename and MoveDir add one for
	// each missing parent of their destination, so a rollback removes it.
	KindMakeDir Kind = "make_dir"
	// KindRemoveDir removes a directory once it is empty.
	KindRemoveDir Kind = "remove_dir"
)

func (k Kind) destructive() bool {
	return k == KindRetire || k == KindRemoveSource || k == KindRemove || k == KindRemoveDir
}

// held reports whether the kind moves its file into a hold before removing it.
func (k Kind) held() bool {
	return k == KindRetire || k == KindRemoveSource || k == KindRemove
}

type status string

const (
	statusIntent  status = "intent"
	statusApplied status = "applied"
	statusDone    status = "done"
	statusAborted status = "aborted"
)

// PlaceMode selects how a place op creates its destination.
type PlaceMode uint8

const (
	// PlaceLink hard-links, falling back to a copy across filesystems or
	// where the filesystem cannot hard-link the file.
	PlaceLink PlaceMode = 0
	// PlaceCopy always copies. It keeps the value it had before modes
	// became flags.
	PlaceCopy PlaceMode = 1
	// PreserveMeta gives a copy the source's permissions and modification
	// time. A link shares them anyway.
	PreserveMeta PlaceMode = 2
)

func (m PlaceMode) copies() bool { return m&PlaceCopy != 0 }

// OpOption configures one op.
type OpOption func(*op)

// RecycleTo makes a Retire or Remove move the file into bin, at its path
// relative to its root, instead of deleting it. bin must be under one of
// the journal's roots.
func RecycleTo(bin string) OpOption {
	return func(o *op) { o.bin, o.recycles = bin, true }
}

// Ancillary marks a Rename of a file the catalog does not name, such as a
// subtitle beside a video. If a rollback cannot rename it back because
// another file took its name, it is left where the group put it and
// reported, and the rest of the group still rolls back.
func Ancillary() OpOption {
	return func(o *op) { o.ancillary = true }
}

// DirMode makes a MakeDir give its directory mode, with its setuid, setgid
// and sticky bits, whatever the umask. The mode must let the owner read,
// write and search the directory, so the group can fill and undo it. Only
// MakeDir takes it.
func DirMode(mode fs.FileMode) OpOption {
	return func(o *op) { o.dirMode = &mode }
}

// BeforeCopy makes a Place call check before it copies: in a copy mode,
// or in link mode because the link could not be made (across filesystems,
// on one without hard links, or of a source with the most links it
// allows). size is the source's size Intend recorded, which is what the
// copy places. An error from check stops the op before anything is placed
// and is returned from Apply. The check is in memory only: recovery rolls
// back an uncommitted placement rather than resuming its copy. Only Place
// takes it.
func BeforeCopy(check func(ctx context.Context, size int64) error) OpOption {
	return func(o *op) { o.beforeCopy = check }
}

// Journal runs groups of file operations against one database and filesystem.
// It acts only on paths under its roots and never through a symbolic link
// below a root.
type Journal struct {
	st    *store.Store
	raw   FS
	fs    pathFS
	roots []root
	// configured are the roots WithRoots named, resolved by New.
	configured []string
	// rootErr names configured roots the journal refused to use.
	rootErr error
	clock   func() time.Time
}

// Option configures a Journal.
type Option func(*Journal)

// WithClock sets the clock used for timestamps.
func WithClock(clock func() time.Time) Option {
	return func(j *Journal) { j.clock = clock }
}

// WithRoots sets the directories the journal may change: library roots,
// download directories and the recycle bin. Each root's own symbolic links
// are resolved now; below a root none is followed.
func WithRoots(roots ...string) Option {
	return func(j *Journal) { j.configured = append(j.configured, roots...) }
}

// New returns a Journal over st and fsys.
func New(st *store.Store, fsys FS, opts ...Option) *Journal {
	j := &Journal{st: st, clock: time.Now}
	for _, opt := range opts {
		opt(j)
	}
	j.raw = fsys
	j.roots, j.rootErr = j.resolveRoots(j.configured)
	j.fs = &rootedFS{fs: fsys, roots: j.roots}
	return j
}

// including returns the journal confined to its roots and paths as well.
// Recovery uses it with the roots a group recorded when it was intended. A
// path that cannot be a root is an error naming it, never skipped.
func (j *Journal) including(paths []string) (*Journal, error) {
	// Each is validated before it is compared: a spelling the journal
	// refuses must not pass for a configured root it cleans to.
	resolved, err := j.resolveRoots(paths)
	if err != nil {
		return nil, err
	}
	var extra []root
	for _, r := range resolved {
		same := func(c root) bool { return c.path == r.path }
		if !slices.ContainsFunc(j.roots, same) && !slices.ContainsFunc(extra, same) {
			extra = append(extra, r)
		}
	}
	if len(extra) == 0 {
		return j, nil
	}
	cp := *j
	cp.roots = append(slices.Clone(j.roots), extra...)
	sortRoots(cp.roots)
	cp.fs = &rootedFS{fs: j.raw, roots: cp.roots}
	return &cp, nil
}

// RootResolver is implemented by an FS whose namespace is not the host's.
// ResolveRoot takes an absolute root path, which may contain "..", and
// returns the path it names with each ".." taken in that namespace, and
// the directory its symbolic links lead to; or an error, such as for a
// ".." out of a directory that is not there, that reads after the root.
type RootResolver interface {
	ResolveRoot(path string) (clean, real string, err error)
}

// resolveRoots resolves paths as roots of the journal's filesystem.
func (j *Journal) resolveRoots(paths []string) ([]root, error) {
	if r, ok := j.raw.(RootResolver); ok {
		return resolveRootsWith(paths, r.ResolveRoot)
	}
	return resolveRoots(paths)
}

// recordedRoot is a root as a group recorded it: the prefix its paths use
// and the directory that prefix resolved to then.
type recordedRoot struct {
	Path string `json:"path"`
	Real string `json:"real"`
}

// includingRecorded is including for roots a group recorded. Each must
// still resolve to the directory it resolved to when it was recorded;
// replaying in the directory it names now would change other files.
func (j *Journal) includingRecorded(recorded []recordedRoot) (*Journal, error) {
	paths := make([]string, 0, len(recorded))
	for _, r := range recorded {
		paths = append(paths, r.Path)
	}
	jr, err := j.including(paths)
	if err != nil {
		return nil, err
	}
	for _, r := range recorded {
		i := slices.IndexFunc(jr.roots, func(c root) bool { return c.path == filepath.Clean(r.Path) })
		if i < 0 || jr.roots[i].real != r.Real {
			now := ""
			if i >= 0 {
				now = jr.roots[i].real
			}
			return nil, fmt.Errorf("root %q resolved to %q when the group was recorded and now resolves to %q; not replayed", r.Path, r.Real, now)
		}
	}
	return jr, nil
}

// encodeRoots records the roots named by used with what they resolve to.
func (j *Journal) encodeRoots(used []string) (string, error) {
	slices.Sort(used)
	recs := make([]recordedRoot, 0, len(used))
	for _, base := range used {
		i := slices.IndexFunc(j.roots, func(c root) bool { return c.path == base || c.real == base })
		if i < 0 {
			return "", fmt.Errorf("%q is not a root", base)
		}
		recs = append(recs, recordedRoot{Path: base, Real: j.roots[i].real})
	}
	raw, err := json.Marshal(recs)
	return string(raw), err
}

// groupRoots returns the roots the paths of ops are under, as recorded.
func (j *Journal) groupRoots(ops []*op) (string, error) {
	var used []string
	for _, o := range ops {
		for _, p := range []string{o.src, o.dst, o.recycle} {
			if p == "" {
				continue
			}
			base, err := j.rootOf(p)
			if err != nil {
				return "", err
			}
			if !slices.Contains(used, base) {
				used = append(used, base)
			}
		}
	}
	return j.encodeRoots(used)
}

func decodeRoots(rows []sqlc.FileOp) ([]recordedRoot, error) {
	// Every row of a group records the same roots; each distinct record is
	// decoded once. Two resolutions recorded for one path are both kept, so
	// replay checks each.
	var out []recordedRoot
	seen := make(map[string]bool)
	for _, row := range rows {
		if strings.TrimSpace(row.Roots) == "" || seen[row.Roots] {
			continue
		}
		seen[row.Roots] = true
		var roots []recordedRoot
		if err := json.Unmarshal([]byte(row.Roots), &roots); err != nil {
			return nil, fmt.Errorf("op %d: decode roots: %w", row.ID, err)
		}
		for _, r := range roots {
			if !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// rootOf returns the prefix of path that names the root containing it.
func (j *Journal) rootOf(path string) (string, error) {
	_, base, _, err := locate(j.roots, path)
	return base, err
}

func (j *Journal) now() string {
	return j.clock().UTC().Format(time.RFC3339Nano)
}

func (j *Journal) withTx(ctx context.Context, fn func(q *sqlc.Queries) error) error {
	return j.st.WithDurableTx(ctx, fn)
}

// Problem is a file the journal kept because it could not prove removing or
// restoring it was safe. Callers surface it as a health message.
type Problem struct {
	GroupID string
	Seq     int64
	Kind    Kind
	Path    string
	Reason  string
	// Retry is set when the op stays open and is retried by the next
	// recovery; otherwise the journal refused and closed it.
	Retry bool
	// RolledBack is set when the problem arose undoing a group that never
	// committed: what it kept may be a file the catalog still names.
	RolledBack bool
}

func (p Problem) String() string {
	s := fmt.Sprintf("%s op %d of group %s on %q: %s", p.Kind, p.Seq, p.GroupID, p.Path, p.Reason)
	if p.Retry {
		s += " (will retry)"
	}
	return s
}

// Placed describes a destination written by a non-destructive op.
type Placed struct {
	Kind     Kind
	Src      string
	Dst      string
	Identity Identity
}

type stage uint8

const (
	stageBuilding stage = iota
	stageIntended
	stageApplied
	stageCommitted
	stageFinished
	stageClosed
)

// op is one row of file_ops plus the in-memory place mode.
type op struct {
	id     int64
	seq    int64
	kind   Kind
	src    string
	dst    string
	hold   string
	srcID  Identity
	dstID  Identity
	status status
	mode   PlaceMode
	// dirMode, when set, is the mode a make_dir op gives its directory.
	dirMode *fs.FileMode
	// recycle is where a retire or remove moves its file instead of
	// deleting it; bin is the recycle bin it was chosen in.
	recycle string
	// recycleID is the copy a recycle across filesystems published at
	// recycle, recorded before publication; zero for a rename.
	recycleID Identity
	// recycleTmp is the staging name recycleID was recorded at; "" means
	// the op's default one.
	recycleTmp string
	bin        string
	// recycles is set by RecycleTo, so an empty bin is refused rather
	// than read as no bin.
	recycles bool
	// stash is set on a retire whose src is a destination of the same group;
	// the old file moves to hold before anything is placed at that path.
	stash bool
	// placedFromSrc is set on a remove_source whose keeper the same group
	// placed from its source, so the keeper's digest is of the source's bytes.
	placedFromSrc bool
	// ancillary is set by Ancillary.
	ancillary bool
	// beforeCopy is set by BeforeCopy.
	beforeCopy func(context.Context, int64) error
}

func opFromRow(row sqlc.FileOp) (*op, error) {
	srcID, err := decodeIdentity(row.SrcIdentity)
	if err != nil {
		return nil, fmt.Errorf("op %d: %w", row.ID, err)
	}
	dstID, err := decodeIdentity(row.DstIdentity)
	if err != nil {
		return nil, fmt.Errorf("op %d: %w", row.ID, err)
	}
	recycleID, recycleTmp, err := decodeRecycleCopy(row.RecycleIdentity)
	if err != nil {
		return nil, fmt.Errorf("op %d: %w", row.ID, err)
	}
	o := &op{
		recycleID:  recycleID,
		recycleTmp: recycleTmp,
		id:         row.ID,
		seq:        row.Seq,
		kind:       Kind(row.Kind),
		src:        row.Src,
		dst:        row.Dst,
		hold:       row.HoldPath,
		srcID:      srcID,
		recycle:    row.RecycleTo,
		dstID:      dstID,
		status:     status(row.Status),
		ancillary:  row.Ancillary != 0,
	}
	o.stash = o.kind == KindRetire && o.src == o.dst
	if row.PlaceMode == "copy" {
		o.mode = PlaceCopy
	}
	return o, nil
}

// placeMode is the place_mode column for o: how a place op creates its
// destination, so recovery can tell its own hard link from anyone else's.
func (o *op) placeMode() string {
	switch {
	case o.kind != KindPlace:
		return ""
	case o.mode.copies():
		return "copy"
	default:
		return "link"
	}
}

// Group is one journaled change: an import, move, rename or delete. Build it
// with Place, Rename, MoveDir, Retire, RemoveSource and Remove, then call
// Intend, Apply, Commit and Finish in order. Close rolls back a group that
// did not commit.
type Group struct {
	j     *Journal
	lock  *MediaLock
	id    string
	jobID sql.NullInt64
	ops   []*op
	// left are the files the group leaves where they are, pinned at Intend.
	left   map[string]*Identity
	stage  stage
	err    error
	report Report
	// binNames are the recycle targets the group has taken, case-folded.
	binNames map[string]bool
}

// RecoveryError is returned by Begin when recovering the media's unfinished
// groups failed. Report holds what that recovery did, including refusals
// whose ops are already closed and so are not reported again.
type RecoveryError struct {
	Report Report
	Err    error
}

func (e *RecoveryError) Error() string { return e.Err.Error() }
func (e *RecoveryError) Unwrap() error { return e.Err }

// Begin opens a group for the media held by lock. A lock runs one group at a
// time, until Finish or Close. Unfinished groups for the same media are
// recovered first. jobID is 0 when no download job applies.
func (j *Journal) Begin(ctx context.Context, lock *MediaLock, jobID int64) (*Group, error) {
	unpin, err := lock.pin(j.st)
	if err != nil {
		return nil, err
	}
	defer unpin()
	g := &Group{j: j, lock: lock, id: newGroupID()}
	if err := lock.reserve(g); err != nil {
		return nil, err
	}
	report, err := j.recoverMedia(ctx, lock.Media())
	if err != nil {
		lock.unreserve(g)
		return nil, &RecoveryError{Report: report, Err: fmt.Errorf("recover unfinished file operations for %s: %w", lock.Media(), err)}
	}
	g.report = report
	if jobID > 0 {
		g.jobID = sql.NullInt64{Int64: jobID, Valid: true}
	}
	return g, nil
}

// Settle finishes the open groups of the media lock holds: groups left by a
// crash or by a failed Close. Scanners call it before they read the media's
// directories, so no half-applied group is mistaken for library content.
func (j *Journal) Settle(ctx context.Context, lock *MediaLock) (Report, error) {
	unpin, err := lock.pin(j.st)
	if err != nil {
		return Report{}, err
	}
	defer unpin()
	// Settle holds the lock's reservation like a group, so no group of
	// this lock runs meanwhile.
	owner := &Group{}
	if err := lock.reserve(owner); err != nil {
		return Report{}, err
	}
	defer lock.unreserve(owner)
	return j.recoverMedia(ctx, lock.Media())
}

// Lstat describes the entry at path, which must be below the journal's
// roots, through the journal's filesystem without following a symlink.
func (j *Journal) Lstat(path string) (fs.FileInfo, error) {
	return j.fs.Lstat(path)
}

// CreateTemp creates the temp file of dir/base for content written by the
// caller, such as a downloaded subtitle. The caller writes, syncs and closes
// it, then publishes it with this group's Rename to dir/base. Its name is
// derived from that destination and the group, so a rollback of the rename
// knows the temp as the group's own and removes it; one no group published
// is deleted by the next Recover.
func (g *Group) CreateTemp(dir, base string) (File, string, error) {
	if base == "" || base == "." || base == ".." || strings.ContainsRune(base, filepath.Separator) {
		return nil, "", fmt.Errorf("temp file base %q is not a file name", base)
	}
	path := publishTempPath(filepath.Join(filepath.Clean(dir), base), g.id)
	f, err := g.j.fs.CreateExcl(path, 0o644)
	if err != nil {
		return nil, "", err
	}
	return f, path, nil
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func newGroupID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// ID returns the group id recorded in file_ops.
func (g *Group) ID() string { return g.id }

func (g *Group) add(o *op) {
	if g.stage != stageBuilding {
		g.err = errors.Join(g.err, fmt.Errorf("cannot add %s op after Intend", o.kind))
		return
	}
	if o.recycles && o.bin == "" {
		g.err = errors.Join(g.err, fmt.Errorf("%s op recycle bin path is empty", o.kind))
		return
	}
	for _, p := range []*string{&o.src, &o.dst, &o.bin} {
		if *p != "" && !g.cleanPath(string(o.kind)+" op", p) {
			return
		}
	}
	g.ops = append(g.ops, o)
}

// cleanPath cleans the absolute path *p under the journal's roots, or
// records why it cannot be used.
func (g *Group) cleanPath(what string, p *string) bool {
	if !filepath.IsAbs(*p) {
		g.err = errors.Join(g.err, fmt.Errorf("%s path %q is not absolute", what, *p))
		return false
	}
	if slices.Contains(strings.Split(filepath.ToSlash(*p), "/"), "..") {
		// Cleaning resolves ".." lexically, not through symlinks.
		g.err = errors.Join(g.err, fmt.Errorf("%s path %q contains \"..\"", what, *p))
		return false
	}
	*p = filepath.Clean(*p)
	if _, err := g.j.rootOf(*p); err != nil {
		g.err = errors.Join(g.err, fmt.Errorf("%s: %w", what, err))
		return false
	}
	return true
}

// Leave records the file at path as left where it is: the group never
// touches it, and its identity at Intend is kept with the group's ops, so a
// later caller can tell it from a file that arrived since. A file Intend
// cannot read, or finds gone, is not recorded.
func (g *Group) Leave(path string) {
	if g.stage != stageBuilding {
		g.err = errors.Join(g.err, errors.New("cannot leave a file after Intend"))
		return
	}
	if !g.cleanPath("left file", &path) {
		return
	}
	if g.left == nil {
		g.left = make(map[string]*Identity)
	}
	g.left[path] = nil
}

// Place creates dst from src. src stays where it is; pair Place with
// RemoveSource to move.
func (g *Group) Place(src, dst string, mode PlaceMode, opts ...OpOption) {
	g.add(withOptions(&op{kind: KindPlace, src: src, dst: dst, mode: mode}, opts))
}

// Rename renames the file at src to dst.
func (g *Group) Rename(src, dst string, opts ...OpOption) {
	g.add(withOptions(&op{kind: KindRename, src: src, dst: dst}, opts))
}

// MoveDir renames the directory at src to dst. Both must be on the same
// filesystem; a cross-device move is a set of Place and RemoveSource ops.
func (g *Group) MoveDir(src, dst string) {
	g.add(&op{kind: KindMoveDir, src: src, dst: dst})
}

// Retire deletes the library file at path after the commit, once keeper is
// verified. keeper may equal path when the group places a new file there.
func (g *Group) Retire(path, keeper string, opts ...OpOption) {
	g.add(withOptions(&op{kind: KindRetire, src: path, dst: keeper}, opts))
}

// RemoveSource deletes the download file src after the commit, once keeper is
// verified.
func (g *Group) RemoveSource(src, keeper string) {
	g.add(&op{kind: KindRemoveSource, src: src, dst: keeper})
}

// Remove deletes the file at path after the commit.
func (g *Group) Remove(path string, opts ...OpOption) {
	g.add(withOptions(&op{kind: KindRemove, src: path}, opts))
}

// MakeDir creates the directory at path. Its parent must exist or be made
// by the group.
func (g *Group) MakeDir(path string, opts ...OpOption) {
	g.add(withOptions(&op{kind: KindMakeDir, dst: path}, opts))
}

// RemoveDir removes the directory at path after the commit, if it is empty
// then. List the removals of nested directories deepest first.
func (g *Group) RemoveDir(path string) {
	g.add(&op{kind: KindRemoveDir, src: path})
}

func withOptions(o *op, opts []OpOption) *op {
	for _, opt := range opts {
		opt(o)
	}
	return o
}

// Intend validates the ops, pins the identity of every file they touch and
// records them durably with status intent. Nothing on disk changes.
func (g *Group) Intend(ctx context.Context) error {
	unpin, err := g.ready(stageBuilding)
	if err != nil {
		return err
	}
	defer unpin()
	if g.err != nil {
		return g.err
	}
	if len(g.ops) == 0 {
		return errors.New("group has no operations")
	}
	// The plan is built on copies: a failed Intend leaves the group as the
	// caller built it, so it can be retried once the disk changes.
	requested := g.ops
	defer func() {
		if g.stage == stageBuilding {
			g.ops = requested
		}
	}()
	ordered := make([]*op, 0, len(g.ops))
	for _, destructive := range []bool{false, true} {
		for _, o := range requested {
			if o.kind.destructive() == destructive {
				cp := *o
				ordered = append(ordered, &cp)
			}
		}
	}
	g.ops = ordered
	if err := g.addParentDirs(); err != nil {
		return err
	}
	if err := g.validate(ctx); err != nil {
		return err
	}

	left := make(map[string]*Identity, len(g.left))
	for path := range g.left {
		// Compared as resolved root plus relative path: a configured root
		// and its resolved spelling name the same files.
		p := g.j.physical(path)
		if slices.ContainsFunc(g.ops, func(o *op) bool {
			_, below := under(p, g.j.physical(o.src))
			return o.src == path || o.dst == path || p == g.j.physical(o.src) || p == g.j.physical(o.dst) || o.kind == KindMoveDir && below
		}) {
			return fmt.Errorf("%q is left by the group and cannot be changed by it", path)
		}
		id, _, err := captureIdentity(ctx, g.j.fs, path)
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
			// A file the group cannot read, or that is gone, is not pinned:
			// it never passes for one the group left.
			continue
		}
		if err != nil {
			return fmt.Errorf("left file: %w", err)
		}
		left[path] = &id
	}

	media := g.lock.Media()
	now := g.j.now()
	roots, err := g.j.groupRoots(g.ops)
	if err != nil {
		return err
	}
	err = g.j.withTx(ctx, func(q *sqlc.Queries) error {
		// Another group's open op may be about to publish to a target.
		var reserved map[string]bool
		var err error
		if slices.ContainsFunc(g.ops, func(o *op) bool { return o.recycle != "" }) {
			if reserved, err = openRecycleTargets(ctx, q); err != nil {
				return err
			}
		}
		for i, o := range g.ops {
			o.seq = int64(i + 1)
			for o.recycle != "" && reserved[recycleKey(o.recycle)] {
				if o.recycle, err = g.recycleTarget(o); err != nil {
					return err
				}
			}
			if o.kind.held() {
				o.hold = holdPathFor(g.id, o.seq, o.src)
			}
			row, err := q.InsertFileOp(ctx, sqlc.InsertFileOpParams{
				GroupID:     g.id,
				Seq:         o.seq,
				JobID:       g.jobID,
				MediaType:   string(media.Type),
				MediaID:     media.ID,
				Kind:        string(o.kind),
				PlaceMode:   o.placeMode(),
				Src:         o.src,
				Dst:         o.dst,
				HoldPath:    o.hold,
				RecycleTo:   o.recycle,
				Roots:       roots,
				SrcIdentity: o.srcID.encode(),
				DstIdentity: o.dstID.encode(),
				Ancillary:   boolInt(o.ancillary),
				CreatedAt:   now,
			})
			if err != nil {
				return fmt.Errorf("record %s op: %w", o.kind, err)
			}
			o.id = row.ID
			o.status = statusIntent
			if o.kind == KindMakeDir {
				// The staging name is free before the row is durable, so
				// whatever is there later appeared after Intend.
				stage := opTempPath(o.dst, o.id)
				if _, taken, err := exists(g.j.fs, stage); err != nil {
					return err
				} else if taken {
					return fmt.Errorf("%w: staging name %q", ErrDestinationExists, stage)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	g.left = left
	g.stage = stageIntended
	return nil
}

// addParentDirs adds a make_dir op before the first op that needs each
// missing parent of a destination, so rollback removes what the group made.
// A parent the caller declared with MakeDir is moved there too.
func (g *Group) addParentDirs() error {
	explicit := make(map[string]*op)
	for _, o := range g.ops {
		if o.kind == KindMakeDir {
			explicit[o.dst] = o
		}
	}
	made := make(map[string]bool)
	// moved maps the destination of each directory move seen so far to its
	// source: what is below the destination then is what is below the
	// source now.
	moved := make(map[string]string)
	now := func(d string) string {
		at, best := d, ""
		for dst, src := range moved {
			if rest, ok := under(d, dst); ok && len(dst) > len(best) {
				at, best = filepath.Join(src, rest), dst
			}
		}
		return at
	}
	out := make([]*op, 0, len(g.ops))
	emitted := make(map[*op]bool)
	var emit func(o *op) error
	emit = func(o *op) error {
		if emitted[o] {
			return nil
		}
		emitted[o] = true
		if !o.kind.destructive() {
			root, err := g.j.rootOf(o.dst)
			if err != nil {
				return err
			}
			var missing []string
			var declared *op
			for d := filepath.Dir(o.dst); d != root && !made[d] && filepath.Dir(d) != d; d = filepath.Dir(d) {
				if e := explicit[d]; e != nil {
					// Declared by the caller: it comes first, with its own
					// parents, wherever it was declared.
					declared = e
					break
				}
				info, ok, err := exists(g.j.fs, now(d))
				if err != nil {
					return err
				}
				if ok {
					if info.Mode()&fs.ModeSymlink != 0 {
						return refuse("%q: %w", d, ErrSymlinkInPath)
					}
					if !info.IsDir() {
						return fmt.Errorf("%q is not a directory", d)
					}
					break
				}
				missing = append(missing, d)
			}
			if declared != nil {
				if err := emit(declared); err != nil {
					return err
				}
			}
			for i := len(missing) - 1; i >= 0; i-- {
				made[missing[i]] = true
				out = append(out, &op{kind: KindMakeDir, dst: missing[i]})
			}
		}
		if o.kind == KindMoveDir {
			moved[o.dst] = o.src
		}
		if o.kind == KindMakeDir {
			made[o.dst] = true
		}
		out = append(out, o)
		return nil
	}
	for _, o := range g.ops {
		if err := emit(o); err != nil {
			return err
		}
	}
	g.ops = out
	return nil
}

func (g *Group) validate(ctx context.Context) error {
	fsys := g.j.fs
	written := make(map[string]*op)
	for _, o := range g.ops {
		if o.ancillary && o.kind != KindRename {
			return fmt.Errorf("%s of %q cannot be ancillary", o.kind, cmp.Or(o.src, o.dst))
		}
		if o.dirMode != nil && o.kind != KindMakeDir {
			return fmt.Errorf("%s of %q cannot take a directory mode", o.kind, cmp.Or(o.src, o.dst))
		}
		if o.beforeCopy != nil && o.kind != KindPlace {
			return fmt.Errorf("%s of %q cannot take a before-copy check", o.kind, cmp.Or(o.src, o.dst))
		}
		if o.kind == KindRemoveDir {
			if _, _, rel, err := locate(g.j.roots, o.src); err != nil {
				return err
			} else if rel == "." {
				return fmt.Errorf("%q is a configured root and cannot be removed", o.src)
			}
		}
		if base := o.mode &^ PreserveMeta; o.kind == KindPlace && base != PlaceLink && base != PlaceCopy {
			return fmt.Errorf("unknown place mode %d for %q", o.mode, o.dst)
		}
		if (o.kind == KindPlace || o.kind == KindRename) && strings.HasSuffix(o.dst, TempFileSuffix) {
			return fmt.Errorf("%q ends in %q, which startup removes as a stale temp", o.dst, TempFileSuffix)
		}
		if !o.kind.destructive() {
			if _, dup := written[o.dst]; dup {
				return fmt.Errorf("two operations write %q", o.dst)
			}
			written[o.dst] = o
		}
	}
	for _, m := range g.ops {
		if m.kind != KindMoveDir {
			continue
		}
		for _, o := range g.ops {
			// The move would relocate a destination after it is written, or a
			// file before the group deletes it.
			path := o.dst
			if o.kind.destructive() {
				path = o.src
			}
			if o != m && strings.HasPrefix(path, m.src+string(filepath.Separator)) {
				return fmt.Errorf("%q is inside %q, which the same group moves", path, m.src)
			}
		}
	}
	stashed := make(map[string]bool)
	// digests lists files the group writes that keep a file other than
	// their own source, so verifying them before a removal needs a digest.
	digests := make(map[string]bool)
	keepers := make(map[string]bool)
	for _, o := range g.ops {
		if o.kind == KindRetire && written[o.src] != nil {
			if o.dst != o.src {
				return fmt.Errorf("retire of %q must keep the file the group writes there", o.src)
			}
			o.stash = true
			stashed[o.src] = true
		} else if o.kind == KindRetire && o.src == o.dst {
			return fmt.Errorf("retire of %q keeps itself: the group must write a replacement there", o.src)
		}
		if o.bin != "" && o.kind != KindRetire && o.kind != KindRemove {
			return fmt.Errorf("%s of %q cannot recycle", o.kind, o.src)
		}
		if o.kind == KindRetire || o.kind == KindRemoveSource {
			keepers[o.dst] = true
			w := written[o.dst]
			if w != nil && (w.kind == KindMoveDir || w.kind == KindMakeDir) {
				return fmt.Errorf("directory %q cannot keep a file", o.dst)
			}
			if w != nil && w.src != o.src {
				digests[o.dst] = true
			}
		}
	}
	for _, d := range g.ops {
		// A stashed retire deletes the old file from its hold, not the keeper.
		if d.kind.destructive() && !d.stash && keepers[d.src] {
			return fmt.Errorf("%q keeps another file and cannot be deleted by the same group", d.src)
		}
	}

	captured := make(map[string]Identity)
	full := func(path string) (Identity, error) {
		if id, ok := captured[path]; ok {
			return id, nil
		}
		id, _, err := captureIdentity(ctx, fsys, path)
		if err != nil {
			return Identity{}, err
		}
		captured[path] = id
		return id, nil
	}
	stat := func(path string, dir bool) (Identity, error) {
		info, err := fsys.Lstat(path)
		if err != nil {
			return Identity{}, err
		}
		if dir && !info.IsDir() {
			return Identity{}, fmt.Errorf("%q is not a directory", path)
		}
		if !dir && !info.Mode().IsRegular() {
			return Identity{}, fmt.Errorf("%q is not a regular file (mode %s)", path, info.Mode())
		}
		return statIdentity(fsys, info), nil
	}

	// A recycle target must not be a path the group writes either.
	g.binNames = make(map[string]bool, len(written))
	for path := range written {
		g.binNames[recycleKey(path)] = true
	}
	for _, o := range g.ops {
		switch {
		case o.kind == KindMakeDir:
			if o.src != "" || o.dst == "" {
				return fmt.Errorf("%s op needs only a destination", o.kind)
			}
			if o.dirMode != nil && o.dirMode.Perm()&0o700 != 0o700 {
				return fmt.Errorf("directory %q cannot get mode %s: the owner must read, write and search it", o.dst, *o.dirMode)
			}
		case o.kind == KindRemove || o.kind == KindRemoveDir:
			if o.src == "" || o.dst != "" {
				return fmt.Errorf("%s op needs only a source", o.kind)
			}
		case o.src == "" || o.dst == "":
			return fmt.Errorf("%s op needs a source and a destination", o.kind)
		}
		if !o.kind.destructive() {
			dstInfo, ok, err := exists(fsys, o.dst)
			if err != nil {
				return err
			}
			if ok && !stashed[o.dst] {
				var srcInfo fs.FileInfo
				if o.src != "" {
					if srcInfo, _, err = exists(fsys, o.src); err != nil {
						return err
					}
				}
				if alias, err := o.caseAlias(fsys, srcInfo, dstInfo); err != nil {
					return err
				} else if alias != aliasAtSrc {
					return fmt.Errorf("%w: %q", ErrDestinationExists, o.dst)
				}
			}
		}
		var err error
		switch o.kind {
		case KindPlace:
			// A link that keeps another file needs the digest to verify it;
			// a copy computes one while copying.
			if digests[o.dst] && !o.mode.copies() {
				o.srcID, err = full(o.src)
			} else {
				o.srcID, err = stat(o.src, false)
			}
		case KindRename:
			// A published temp is told from a later file that reused its
			// inode number, size and time only by its bytes.
			if digests[o.dst] || o.publishesTemp(g.id) {
				o.srcID, err = full(o.src)
			} else {
				o.srcID, err = stat(o.src, false)
			}
		case KindRemoveSource:
			// A keeper the group does not place from this download must be
			// proven to hold its bytes, so the download is read in full.
			if w := written[o.dst]; w == nil || w.src != o.src {
				o.srcID, err = full(o.src)
			} else {
				o.srcID, err = stat(o.src, false)
			}
		case KindRetire, KindRemove:
			o.srcID, err = stat(o.src, false)
		case KindMoveDir, KindRemoveDir:
			o.srcID, err = stat(o.src, true)
		case KindMakeDir:
		default:
			return fmt.Errorf("unknown op kind %q", o.kind)
		}
		if err != nil {
			return err
		}
		if (o.kind == KindRetire || o.kind == KindRemoveSource) && written[o.dst] == nil {
			// An existing keeper is pinned now and verified before removal.
			if o.dstID, err = full(o.dst); err != nil {
				return fmt.Errorf("keeper %q: %w", o.dst, err)
			}
		}
		if o.bin != "" {
			if o.recycle, err = g.recycleTarget(o); err != nil {
				return err
			}
		}
	}
	// Different strings can name one entry, through a symlinked directory or
	// a case-insensitive filesystem. A file deleted by the group must not be
	// an existing keeper's entry; two names of one inode in one directory are
	// refused as ambiguous.
	var existingKeepers, caseRenames []*op
	for _, k := range g.ops {
		if (k.kind == KindRetire || k.kind == KindRemoveSource) && written[k.dst] == nil {
			existingKeepers = append(existingKeepers, k)
		}
		if k.caseOnly() {
			caseRenames = append(caseRenames, k)
		}
	}
	if len(existingKeepers) == 0 && len(caseRenames) == 0 {
		return nil
	}
	for _, d := range g.ops {
		if !d.kind.destructive() || d.stash {
			continue
		}
		for _, k := range existingKeepers {
			if k.dstID.SysID == "" || k.dstID.SysID != d.srcID.SysID {
				continue
			}
			same, err := sameDir(fsys, filepath.Dir(d.src), filepath.Dir(k.dst))
			if err != nil {
				return err
			}
			if same {
				return fmt.Errorf("%q may be the same entry as keeper %q", d.src, k.dst)
			}
		}
		// On a case-insensitive filesystem a case-only rename and a removal
		// of either spelling name one entry: the removal would delete what
		// the rename published.
		for _, r := range caseRenames {
			if !strings.EqualFold(filepath.Base(d.src), filepath.Base(r.src)) {
				continue
			}
			if d.srcID.SysID == "" || d.srcID.SysID != r.srcID.SysID {
				continue
			}
			// Either path may spell the directory differently too.
			same, err := sameDir(fsys, filepath.Dir(d.src), filepath.Dir(r.src))
			if err != nil {
				return err
			}
			if same {
				return fmt.Errorf("%q is the entry the group renames to %q", d.src, r.dst)
			}
		}
	}
	return nil
}

// physical spells path as its root's resolved path plus the path below
// it; a path outside every root is returned as it is.
func (j *Journal) physical(path string) string {
	real, _, rel, err := locate(j.roots, path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Join(real, rel)
}

// sameDir reports whether two directory paths resolve to one directory.
func sameDir(fsys pathFS, a, b string) (bool, error) {
	ai, err := fsys.Lstat(a + string(filepath.Separator))
	if err != nil {
		return false, err
	}
	bi, err := fsys.Lstat(b + string(filepath.Separator))
	if err != nil {
		return false, err
	}
	return sameEntry(fsys, ai, bi), nil
}

// recycleTarget returns the free path in the op's recycle bin that mirrors
// the file's path below its root. A name taken on disk or by the group, or
// one with the temp suffix, gets a timestamp before its extension. Names
// the group takes are compared without case: on a case-insensitive bin two
// of them would be one entry.
func (g *Group) recycleTarget(o *op) (string, error) {
	_, _, rel, err := locate(g.j.roots, o.src)
	if err != nil {
		return "", err
	}
	base := filepath.Join(o.bin, rel)
	if _, err := g.j.rootOf(base); err != nil {
		return "", err
	}
	target, err := g.j.freeRecycleName(base, func(name string) bool { return g.binNames[recycleKey(name)] })
	if err != nil {
		return "", err
	}
	g.binNames[recycleKey(target)] = true
	return target, nil
}

// recycleKey is the key under which a recycle target is reserved: names
// that differ only in case, in any script, are one entry in a bin on a
// case-insensitive filesystem. Each rune becomes the least of its
// Unicode simple case folding orbit, so letters that fold together but
// lower apart, as capital and final sigma do, share a key.
func recycleKey(path string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, path)
}

// openRecycleTargets returns the keys of the recycle targets of every open
// op, read in the writer transaction q that reserves new ones.
func openRecycleTargets(ctx context.Context, q *sqlc.Queries) (map[string]bool, error) {
	targets, err := q.ListOpenRecycleTargets(ctx)
	if err != nil {
		return nil, fmt.Errorf("list recycle targets: %w", err)
	}
	reserved := make(map[string]bool, len(targets))
	for _, t := range targets {
		reserved[recycleKey(t)] = true
	}
	return reserved, nil
}

// freeRecycleName returns base, or base with a timestamp before its
// extension, whichever is first free on disk and not taken.
func (j *Journal) freeRecycleName(base string, taken func(string) bool) (string, error) {
	ext := filepath.Ext(base)
	stamp := j.clock().UTC().UnixNano()
	for i := 0; ; i++ {
		target := base
		if i > 0 {
			target = stampedPath(base, ext, stamp+int64(i-1))
		}
		// Recovery sweeps a name with the temp suffix as stale.
		if taken(target) || strings.HasSuffix(target, TempFileSuffix) {
			continue
		}
		_, ok, err := exists(j.fs, target)
		if err != nil {
			return "", err
		}
		if !ok {
			return target, nil
		}
	}
}

// Apply performs the non-destructive ops. Every destination is published
// without replacing anything and its directory is synced. After a failure
// Apply can be called again: steps already done are verified and kept.
func (g *Group) Apply(ctx context.Context) error {
	unpin, err := g.ready(stageIntended)
	if err != nil {
		return err
	}
	defer unpin()
	markPlacedKeepers(g.ops)
	for _, o := range g.ops {
		if o.stash {
			if err := g.j.stash(ctx, o); err != nil {
				return err
			}
		}
	}
	placed := make(map[string]Identity)
	for _, o := range g.ops {
		if o.kind.destructive() {
			continue
		}
		id, err := g.j.applyNonDestructive(ctx, o)
		if err != nil {
			return fmt.Errorf("%s %q -> %q: %w", o.kind, o.src, o.dst, err)
		}
		o.dstID = id
		placed[o.dst] = id
	}
	for _, o := range g.ops {
		if o.kind != KindRetire && o.kind != KindRemoveSource {
			continue
		}
		if id, ok := placed[o.dst]; ok {
			o.dstID = id
		} else {
			info, err := g.j.fs.Lstat(o.dst)
			if err != nil {
				return fmt.Errorf("keeper %q: %w", o.dst, err)
			}
			if !o.dstID.statMatches(g.j.fs, info) {
				return fmt.Errorf("keeper %q changed after it was recorded", o.dst)
			}
		}
		if o.kind == KindRemoveSource && !o.keepsSourceBytes() {
			return fmt.Errorf("keeper %q does not hold the bytes of %q", o.dst, o.src)
		}
	}
	for _, o := range g.ops {
		if o.recycle != "" {
			if err := g.j.probeRecycle(o); err != nil {
				return err
			}
		}
	}
	g.stage = stageApplied
	return nil
}

// Placed lists the destinations of Place, Rename and MoveDir, valid after
// Apply. Directories the group made are not listed.
func (g *Group) Placed() []Placed {
	var out []Placed
	for _, o := range g.ops {
		if !o.kind.destructive() && o.kind != KindMakeDir && g.stage >= stageApplied && g.stage <= stageFinished {
			out = append(out, Placed{Kind: o.kind, Src: o.src, Dst: o.dst, Identity: o.dstID})
		}
	}
	return out
}

// Removed is a file a finished group removed: deleted, or moved to
// RecycledTo.
type Removed struct {
	Kind       Kind
	Path       string
	RecycledTo string
}

// Removed lists the files the group's removals took away, after Finish.
// Files kept because removing them was not proven safe are not listed.
func (g *Group) Removed() []Removed {
	var out []Removed
	for _, o := range g.ops {
		if o.kind.held() && o.status == statusDone {
			out = append(out, Removed{Kind: o.kind, Path: o.src, RecycledTo: o.recycle})
		}
	}
	return out
}

// Commit is the single commit point. One durable transaction marks every op
// applied and runs fn, which writes catalog rows and job transitions with q.
// If fn fails nothing is committed and Close rolls the group back.
func (g *Group) Commit(ctx context.Context, fn func(q *sqlc.Queries) error) error {
	unpin, err := g.ready(stageApplied)
	if err != nil {
		return err
	}
	defer unpin()
	err = g.j.withTx(ctx, func(q *sqlc.Queries) error {
		for _, o := range g.ops {
			if o.dstID.isZero() {
				continue
			}
			n, err := q.SetFileOpDstIdentity(ctx, sqlc.SetFileOpDstIdentityParams{DstIdentity: o.dstID.encode(), ID: o.id})
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("record identity of %s op %d: op is no longer an intent", o.kind, o.seq)
			}
		}
		n, err := q.CommitFileOpGroup(ctx, g.id)
		if err != nil {
			return err
		}
		if n != int64(len(g.ops)) {
			return fmt.Errorf("commit group %s: %d of %d ops were pending", g.id, n, len(g.ops))
		}
		// What the group left, as Intend pinned it, is recorded only by a
		// group that commits: only a committed group's leftovers are ever
		// read, and a group that rolls back would leave unusable rows.
		for path, id := range g.left {
			if err := q.InsertFileOpLeftover(ctx, sqlc.InsertFileOpLeftoverParams{GroupID: g.id, Path: path, Identity: id.encode()}); err != nil {
				return fmt.Errorf("record left file %q: %w", path, err)
			}
		}
		if fn != nil {
			return fn(q)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, o := range g.ops {
		o.status = statusApplied
	}
	g.stage = stageCommitted
	return nil
}

// Finish performs the destructive ops, each only after its keeper is
// verified, and closes out the group. Files that cannot be proven safe to
// remove are kept and reported.
func (g *Group) Finish(ctx context.Context) (Report, error) {
	unpin, err := g.ready(stageCommitted)
	if err != nil {
		return g.report, err
	}
	defer unpin()
	if err := g.j.rollForward(ctx, g.id, g.ops, &g.report); err != nil {
		return g.report, err
	}
	g.stage = stageFinished
	g.lock.unreserve(g)
	return g.report, nil
}

// Close rolls back a group that has not committed and makes it unusable. A
// committed group that did not finish, or a rollback that returns
// ErrPending, is completed by the next Begin for the same media or by
// Recover. Close frees the lock for another group but does not release it.
func (g *Group) Close(ctx context.Context) (Report, error) {
	if g.stage == stageClosed {
		return g.report, nil
	}
	defer func() {
		g.stage = stageClosed
		g.lock.unreserve(g)
	}()
	if g.stage != stageIntended && g.stage != stageApplied {
		return g.report, nil
	}
	unpin, err := g.lock.pin(g.j.st)
	if err != nil {
		return g.report, err
	}
	defer unpin()
	// A commit that reported an error may still have landed; the database
	// decides whether this group rolls back or forward.
	rows, err := g.j.st.ReadQueries().ListFileOpsByGroup(ctx, g.id)
	if err != nil {
		return g.report, fmt.Errorf("read group %s: %w", g.id, err)
	}
	if len(rows) == 0 {
		return g.report, nil
	}
	report, err := g.j.recoverGroup(ctx, rows)
	g.report.merge(report)
	return g.report, err
}

// ready admits one step; the caller runs unpin when the step returns.
func (g *Group) ready(want stage) (unpin func(), _ error) {
	if g.stage != want {
		return nil, fmt.Errorf("group %s is not ready for this step", g.id)
	}
	if (want == stageIntended || want == stageApplied) && g.err != nil {
		return nil, g.err
	}
	return g.lock.pin(g.j.st)
}

// keepsSourceBytes reports whether a remove_source keeper holds exactly the
// bytes of the download it lets the journal delete.
// A keeper that is the source's own inode holds its bytes by definition;
// one the group copied from the source carries the digest of what was
// copied, the source checked unchanged throughout; any other must carry the
// source's recorded digest.
func (o *op) keepsSourceBytes() bool {
	if o.dstID.SysID != "" && o.dstID.SysID == o.srcID.SysID {
		return true
	}
	if o.dstID.ContentHash == "" {
		return false
	}
	return o.placedFromSrc || o.dstID.ContentHash == o.srcID.ContentHash
}

// markPlacedKeepers flags each remove_source whose keeper the same group
// placed from its source.
func markPlacedKeepers(ops []*op) {
	placed := make(map[[2]string]bool)
	for _, p := range ops {
		if p.kind == KindPlace {
			placed[[2]string{p.src, p.dst}] = true
		}
	}
	for _, o := range ops {
		if o.kind == KindRemoveSource && placed[[2]string{o.src, o.dst}] {
			o.placedFromSrc = true
		}
	}
}
