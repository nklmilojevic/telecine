package fsjournal

import (
	"context"
	"io/fs"
)

// PathFS is the path-based view the journal's steps run on.
type PathFS = pathFS

// Rooted returns the journal's view of fsys confined to roots.
func Rooted(fsys FS, roots ...string) PathFS {
	resolved, _ := resolveRoots(roots)
	return &rootedFS{fs: fsys, roots: resolved}
}

func MkdirAllSynced(fsys PathFS, dir string) error { return mkdirAllSynced(fsys, "/", dir) }

func MkdirAllSyncedBelow(fsys PathFS, root, dir string) error { return mkdirAllSynced(fsys, root, dir) }

var (
	RenameNoReplaceOrLink = renameNoReplaceOrLink

	CaptureIdentity = captureIdentity
	TempPathFor     = tempPathFor
	OpTempPath      = opTempPath
	HoldPathFor     = holdPathFor
	DecodeIdentity  = decodeIdentity
)

// RecycleProbePath is the probe name a recycling op with id uses in dir.
func RecycleProbePath(dir string, id int64) string {
	return recycleProbePath(dir, &op{id: id})
}

func (id Identity) Encode() string { return id.encode() }

func (id Identity) MatchesFile(ctx context.Context, fsys PathFS, path string, info fs.FileInfo) (bool, error) {
	return id.matchesFile(ctx, fsys, path, info)
}

func (id Identity) SameContent(ctx context.Context, fsys PathFS, path string, info fs.FileInfo) (bool, error) {
	return id.sameContent(ctx, fsys, path, info)
}

func (id Identity) SameInode(fsys PathFS, info fs.FileInfo) bool { return id.sameInode(fsys, info) }

func CopyAtomic(ctx context.Context, fsys PathFS, src, dst string, want Identity, staged func(Identity) error) (Identity, error) {
	var hook func(Identity, File, File) error
	if staged != nil {
		hook = func(id Identity, _, _ File) error { return staged(id) }
	}
	return copyAtomic(ctx, fsys, src, dst, tempPathFor(dst), want, copyFresh, nil, hook)
}
