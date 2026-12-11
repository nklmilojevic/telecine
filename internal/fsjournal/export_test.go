package fsjournal

import (
	"context"
	"io/fs"
)

var (
	MkdirAllSynced        = mkdirAllSynced
	RenameNoReplaceOrLink = renameNoReplaceOrLink
	CopyAtomic            = copyAtomic
	CaptureIdentity       = captureIdentity
	TempPathFor           = tempPathFor
	HoldPathFor           = holdPathFor
	DecodeIdentity        = decodeIdentity
)

func (id Identity) Encode() string { return id.encode() }

func (id Identity) MatchesFile(ctx context.Context, fsys FS, path string, info fs.FileInfo) (bool, error) {
	return id.matchesFile(ctx, fsys, path, info)
}

func (id Identity) SameContent(ctx context.Context, fsys FS, path string, info fs.FileInfo) (bool, error) {
	return id.sameContent(ctx, fsys, path, info)
}

func (id Identity) SameInode(fsys FS, info fs.FileInfo) bool { return id.sameInode(fsys, info) }
