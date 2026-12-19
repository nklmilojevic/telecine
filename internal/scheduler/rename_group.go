package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
	"github.com/nklmilojevic/telecine/internal/subtitle"
)

// ownedSubtitle is a subtitle file of a video and the tail of its name after
// the video's stem: language, flags and extension, as written.
type ownedSubtitle struct{ path, tail string }

// ownedSubtitles lists the regular subtitle files the scanner assigns to
// the video at video, each with a VobSub .sub's .idx indexes beside it. A
// video that shares its stem with another video in its folder owns none:
// they stay with that video. conflict is why renaming the video would
// leave one of its subtitles behind or split a VobSub from an index, which
// only a rename that moves the video meets. linked is a subtitle the
// scanner pairs with the video that is a link the rename cannot carry: it
// conflicts only with a rename that changes more than the case of the
// video's name in its folder. dependent is a same-stem link to the video
// itself, no other video, which a rename would leave dangling: it
// conflicts with any rename but one the filesystem makes to the same entry,
// changing only the case of its name (renameConflict).
func ownedSubtitles(video string) (subs []ownedSubtitle, conflict, linked, dependent, err error) {
	dir, ext := filepath.Dir(video), filepath.Ext(video)
	stem := strings.TrimSuffix(filepath.Base(video), ext)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("list the subtitles beside %q: %w", video, err)
	}
	self := selfEntry(dir, entries, video)
	// Every same-stem video is looked at: a link to the video is a
	// conflict whichever other video's name sorts before it.
	sibling := false
	for _, e := range entries {
		name := e.Name()
		// Stems compare as the scanner compares them, lowercased.
		if name != self && subtitle.IsVideoFile(name, ext) && isFile(filepath.Join(dir, name)) &&
			strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name))) == strings.ToLower(stem) { //nolint:staticcheck // EqualFold also equates s and ſ, which the scanner does not
			if linksTo(filepath.Join(dir, name), video) {
				dependent = cmp.Or(dependent, fmt.Errorf("%q is a link to %q, which renaming the video would break", filepath.Join(dir, name), video))
				continue
			}
			sibling = true
		}
	}
	if sibling {
		return nil, nil, nil, dependent, nil
	}
	var out []ownedSubtitle
	var vobsubs []ownedSubtitle
	for _, sub := range subtitle.SidecarsAmong(video, entries) {
		name := filepath.Base(sub.Path)
		subExt := filepath.Ext(name)
		suffix, ok := subtitle.SidecarSuffix(stem, strings.TrimSuffix(name, subExt))
		if !ok {
			continue
		}
		if !isRegular(sub.Path) {
			// A link the journal cannot move as a file: renaming the video
			// would take the subtitle from it.
			linked = cmp.Or(linked, fmt.Errorf("the subtitle %q is a link the rename cannot carry", sub.Path))
			continue
		}
		s := ownedSubtitle{path: sub.Path, tail: suffix + subExt}
		out = append(out, s)
		if strings.EqualFold(subExt, ".sub") {
			vobsubs = append(vobsubs, s)
		}
	}
	idxs, idxConflict := vobSubIndexes(dir, entries, vobsubs)
	return append(out, idxs...), cmp.Or(conflict, idxConflict), linked, dependent, nil
}

// renameConflict is why the video at from cannot be renamed to to, given
// what ownedSubtitles found: a linked subtitle stays paired with the video
// a rename only changes the case of, in its folder, as the scanner
// compares stems lowercased; a link to the video still resolves when the
// filesystem, ignoring case, makes the rename to the same entry.
func renameConflict(from, to string, conflict, linked, dependent error) error {
	if conflict != nil {
		return conflict
	}
	if dependent != nil && !sameEntryInAnotherCase(from, to) {
		return dependent
	}
	if linked == nil {
		return nil
	}
	stem := func(p string) string { return strings.ToLower(strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))) }
	if filepath.Dir(from) == filepath.Dir(to) && stem(from) == stem(to) {
		return nil
	}
	return linked
}

// sameEntryInAnotherCase reports whether to names from's directory entry in
// another case: on a filesystem that ignores case, to reaches from, and no
// entry of their folder is spelled as to is. A separate hard link of from
// spelled as to is another entry.
func sameEntryInAnotherCase(from, to string) bool {
	dir := filepath.Dir(from)
	if filepath.Dir(to) != dir || strings.ToLower(filepath.Base(from)) != strings.ToLower(filepath.Base(to)) { //nolint:staticcheck // EqualFold also equates s and ſ, which a filesystem may not
		return false
	}
	a, aerr := os.Lstat(from)
	b, berr := os.Lstat(to)
	if aerr != nil || berr != nil || !os.SameFile(a, b) {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Name() == filepath.Base(to) {
			return e.Name() == filepath.Base(from)
		}
	}
	return true
}

// linksTo reports whether path is a symbolic link whose resolution goes
// through the directory entry of video, so renaming the video breaks it. A
// link to another hard link of the same file does not: the entry it ends
// at is compared, not the file. On a filesystem that ignores case, a link
// naming the video in another case reaches the video's entry when no entry
// is spelled as it names.
func linksTo(path, video string) bool {
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	dir := filepath.Dir(video)
	if !sameDir(filepath.Dir(resolved), dir) {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	name, self := filepath.Base(resolved), selfEntry(dir, entries, video)
	for _, e := range entries {
		if e.Name() == name {
			return name == self
		}
	}
	if !strings.EqualFold(name, self) {
		return false
	}
	a, aerr := os.Stat(resolved)
	b, berr := os.Stat(video)
	return aerr == nil && berr == nil && os.SameFile(a, b)
}

// sameDir reports whether a and b name the same directory.
func sameDir(a, b string) bool {
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && ai.IsDir() && os.SameFile(ai, bi)
}

// selfEntry is the name video has among entries of its directory: its own
// spelling, or, on a filesystem that ignores case, the one spelling of it
// that is the same file.
func selfEntry(dir string, entries []os.DirEntry, video string) string {
	base := filepath.Base(video)
	for _, e := range entries {
		if e.Name() == base {
			return base
		}
	}
	info, err := os.Stat(video)
	if err != nil {
		return base
	}
	for _, e := range entries {
		if !strings.EqualFold(e.Name(), base) {
			continue
		}
		if other, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && os.SameFile(info, other) {
			return e.Name()
		}
	}
	return base
}

// vobSubIndexes gives each .idx index beside a VobSub .sub to that .sub:
// to the one in the folder whose stem it has, or else to the one whose stem
// it has ignoring case. An index of a .sub that is not among subs stays
// with it. An index the planner cannot give to exactly one .sub, a linked
// index, or one whose new name another index of the same .sub would take
// is left out and returned as the conflict that refuses moving the video,
// so no .sub is moved without one of its indexes.
func vobSubIndexes(dir string, entries []os.DirEntry, subs []ownedSubtitle) (out []ownedSubtitle, conflict error) {
	stemOf := func(name string) string { return strings.TrimSuffix(name, filepath.Ext(name)) }
	var all []string
	for _, e := range entries {
		if strings.EqualFold(filepath.Ext(e.Name()), ".sub") && isFile(filepath.Join(dir, e.Name())) {
			all = append(all, e.Name())
		}
	}
	owners := func(idx string, match func(a, b string) bool) []string {
		var out []string
		for _, sub := range all {
			if match(stemOf(sub), stemOf(idx)) {
				out = append(out, sub)
			}
		}
		return out
	}
	moving := func(sub string) (ownedSubtitle, bool) {
		for _, s := range subs {
			if filepath.Base(s.path) == sub {
				return s, true
			}
		}
		return ownedSubtitle{}, false
	}
	taken := make(map[string]string)
	for _, e := range entries {
		idx := e.Name()
		path := filepath.Join(dir, idx)
		if !strings.EqualFold(filepath.Ext(idx), ".idx") || !isFile(path) {
			continue
		}
		owner := owners(idx, func(a, b string) bool { return a == b })
		if len(owner) == 0 {
			owner = owners(idx, strings.EqualFold)
		}
		var sub ownedSubtitle
		var moves int
		for _, o := range owner {
			if s, ok := moving(o); ok {
				sub, moves = s, moves+1
			}
		}
		switch {
		case moves == 0:
			continue
		case len(owner) > 1:
			conflict = cmp.Or(conflict, fmt.Errorf("the VobSub index %q belongs to more than one subtitle", path))
			continue
		case !isRegular(path):
			conflict = cmp.Or(conflict, fmt.Errorf("the VobSub index %q is a link the rename cannot carry", path))
			continue
		}
		tail := stemOf(sub.tail) + filepath.Ext(idx)
		if other, ok := taken[tail]; ok {
			conflict = cmp.Or(conflict, fmt.Errorf("the VobSub indexes %q and %q would both be renamed to the same name", filepath.Join(dir, other), path))
			continue
		}
		taken[tail] = idx
		out = append(out, ownedSubtitle{path: path, tail: tail})
	}
	return out, conflict
}

func isRegular(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// isFile reports whether path is a file or a link to one, as the subtitle
// scanner counts files.
func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// nameBudget is the extension a video's new name is rendered with so that
// each of its subtitles, named after it, fits the same limits: ext itself,
// or a placeholder as long as the longest subtitle tail.
func nameBudget(ext string, subs []ownedSubtitle) string {
	n := len(ext)
	for _, s := range subs {
		n = max(n, len(s.tail))
	}
	if n == len(ext) {
		return ext
	}
	return "." + strings.Repeat("_", n-1)
}

// withExtension replaces the extension budget a path was rendered with by
// ext. It refuses a path whose file name the budget left without a stem.
func withExtension(rendered, budget, ext string) (string, error) {
	path := strings.TrimSuffix(rendered, budget)
	if path == "" || strings.HasSuffix(path, string(filepath.Separator)) {
		return "", fmt.Errorf("the naming format leaves no room for a file name in %q beside its subtitles", filepath.Dir(rendered))
	}
	return path + ext, nil
}

// renameWithSubtitles renames the library video at from to to, and each of
// subs to the new stem with its tail, as one journal group. commit writes
// the catalog in the group's commit transaction, so a crash before it
// renames every file back and a crash after it leaves them all renamed.
// committed reports whether the commit landed, even when finishing the
// group afterwards failed. A subtitle is renamed as an ancillary file: if
// rollback cannot rename it back because its old name was taken, it stays
// at its new name rather than keeping the video from rolling back, and the
// returned error says so.
func renameWithSubtitles(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock, from, to string, subs []ownedSubtitle, commit func(q *sqlc.Queries) error) (committed bool, err error) {
	dir := filepath.Dir(to)
	newStem := strings.TrimSuffix(filepath.Base(to), filepath.Ext(to))
	if err := checkSubtitleOwnership(from, to, subs); err != nil {
		return false, err
	}
	g, err := j.Begin(ctx, lock, 0)
	if err != nil {
		return false, err
	}
	defer func() {
		report, cerr := g.Close(context.WithoutCancel(ctx))
		if err != nil {
			// A subtitle rollback could not put back is left at its new
			// name and closed: this is the only place that says where it is.
			for _, p := range report.Problems {
				err = errors.Join(err, errors.New(p.String()))
			}
		}
		if cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()
	g.Rename(from, to)
	for _, s := range subs {
		if dst := filepath.Join(dir, newStem+s.tail); dst != s.path {
			// A subtitle has no catalog row: one that cannot be renamed
			// back must not keep the video from being.
			g.Rename(s.path, dst, fsjournal.Ancillary())
		}
	}
	if err := g.Intend(ctx); err != nil {
		return false, err
	}
	if err := g.Apply(ctx); err != nil {
		return false, err
	}
	if err := g.Commit(ctx, commit); err != nil {
		return false, err
	}
	_, err = g.Finish(ctx)
	return true, err
}

// libraryVideo is a video in a folder as the subtitle scanner sees it.
type libraryVideo struct{ path, stem string }

// checkSubtitleOwnership refuses renaming the video at from to to, with
// subs, when the subtitle scanner would then pair a subtitle differently
// than the rename means: a moved subtitle that another video in the new
// folder would claim or share, or a subtitle already there that the new
// name would take from the video it belongs to.
func checkSubtitleOwnership(from, to string, subs []ownedSubtitle) error {
	dir, ext := filepath.Dir(to), filepath.Ext(to)
	newStem := strings.TrimSuffix(filepath.Base(to), ext)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list %q to check whose subtitles are there: %w", dir, err)
	}
	// The video being renamed is in the new folder only when the rename
	// stays in its folder; there it is the entry that names it. Elsewhere a
	// name, even of the same file, is another video that stays.
	self := ""
	if filepath.Dir(from) == dir {
		self = selfEntry(dir, entries, from)
	}
	aliasKept := sameEntryInAnotherCase(from, to)
	fromStem := strings.ToLower(strings.TrimSuffix(filepath.Base(from), filepath.Ext(from)))
	var others []libraryVideo
	var fromHere *libraryVideo
	for _, e := range entries {
		if !subtitle.IsVideoFile(e.Name(), ext) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if info, serr := os.Stat(p); serr != nil || !info.Mode().IsRegular() {
			continue
		}
		// A same-stem link to the video is no other video, as ownedSubtitles
		// has it, where the rename keeps it resolving: one that only changes
		// the case of the video's name, to the same entry. A link under
		// another name is a video the scanner sees, owning its subtitles.
		if aliasKept && linksTo(p, from) && strings.ToLower(strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))) == fromStem { //nolint:staticcheck // as the scanner compares stems
			continue
		}
		v := libraryVideo{path: p, stem: strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))}
		if e.Name() == self {
			fromHere = &v
			continue
		}
		if p == to {
			continue
		}
		others = append(others, v)
	}
	after := append(slices.Clone(others), libraryVideo{path: to, stem: newStem})
	before := slices.Clone(others)
	if fromHere != nil {
		before = append(before, *fromHere)
	}

	beforeOwners, afterOwners := indexOwners(before), indexOwners(after)
	moving := make(map[string]bool, 2*len(subs))
	for _, s := range subs {
		name := newStem + s.tail
		moving[s.path] = true
		moving[filepath.Join(dir, name)] = true
		if !isSubtitleName(name) {
			continue
		}
		for _, owner := range afterOwners.owners(name) {
			if owner != to {
				return fmt.Errorf("%w: subtitle %q would belong to %q", fsjournal.ErrDestinationExists, filepath.Join(dir, name), owner)
			}
		}
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if moving[p] || !isSubtitleName(e.Name()) || !isFile(p) {
			continue
		}
		kept := afterOwners.owners(e.Name())
		for _, owner := range beforeOwners.owners(e.Name()) {
			if fromHere != nil && owner == fromHere.path {
				continue
			}
			if !slices.Contains(kept, owner) {
				return fmt.Errorf("%w: renaming %q to %q would take the subtitle %q from %q", fsjournal.ErrDestinationExists, from, to, p, owner)
			}
		}
	}
	return nil
}

// ownerIndex groups videos by their stem as the subtitle scanner compares
// stems, in lower case, so a subtitle's owners are found from its own name
// rather than by testing it against every video.
type ownerIndex map[string][]string

func indexOwners(videos []libraryVideo) ownerIndex {
	ix := make(ownerIndex, len(videos))
	for _, v := range videos {
		k := strings.ToLower(v.stem)
		ix[k] = append(ix[k], v.path)
	}
	return ix
}

// owners lists the videos the subtitle scanner gives the subtitle named
// name to (subtitle.OwnsSidecar): those with the longest stem its name
// starts with, ending where the name does or at a dot.
func (ix ownerIndex) owners(name string) []string {
	lower := strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
	for i := len(lower); i >= 0; i-- {
		if i < len(lower) && lower[i] != '.' {
			continue
		}
		if paths, ok := ix[lower[:i]]; ok {
			return paths
		}
	}
	return nil
}

// isSubtitleName reports whether the subtitle scanner reads a file named
// name as a subtitle.
func isSubtitleName(name string) bool {
	return subtitle.IsSubtitleExtension(filepath.Ext(name))
}

// settleRenames finishes or undoes the earlier file operations of the media
// lock holds. It fails when the journal left an op open, or could not undo
// one, because the catalog then does not say where that file is.
func settleRenames(ctx context.Context, j *fsjournal.Journal, lock *fsjournal.MediaLock) error {
	report, err := j.Settle(ctx, lock)
	if err != nil {
		return err
	}
	var kept []string
	for _, p := range report.Problems {
		if !p.Retry && !p.RolledBack && keepsOnlyAFile(p.Kind) {
			// A committed group kept a file it was to delete and closed
			// the op: the catalog already says where every file is. A
			// rollback's refusal is reported: what it kept in a hold may be
			// the file the catalog names.
			continue
		}
		kept = append(kept, p.String())
	}
	if len(kept) == 0 {
		return nil
	}
	return fmt.Errorf("finish earlier file operations of %s: %s", lock.Media(), strings.Join(kept, "; "))
}

// keepsOnlyAFile reports whether refusing an op of kind leaves a file the
// op was to delete, and nothing the catalog depends on.
func keepsOnlyAFile(kind fsjournal.Kind) bool {
	switch kind {
	case fsjournal.KindRetire, fsjournal.KindRemoveSource, fsjournal.KindRemove, fsjournal.KindRemoveDir:
		return true
	}
	return false
}
