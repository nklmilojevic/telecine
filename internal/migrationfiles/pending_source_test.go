package migrationfiles_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/migrationfiles"
	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// intendOp records an op of its own group that has not committed.
func intendOp(t *testing.T, st *store.Store, group, kind, src, dst string) {
	t.Helper()
	if _, err := st.WriteQueries().InsertFileOp(context.Background(), sqlc.InsertFileOpParams{
		GroupID: group, Seq: 1, MediaType: "movie", MediaID: 1, Kind: kind,
		Src: src, Dst: dst, Roots: "[]", SrcIdentity: "{}", DstIdentity: "{}", CreatedAt: "2026-12-18T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
}

// A rename or folder move that has recorded its intent but not applied it
// still leaves its file or folder at the source. Apply needs no writer, so
// it can rename the source away while the migration holds the writer, and
// the move's commit then updates only its own media: a row the migration
// wrote at the source would name nothing. A placement copies or links and
// leaves its source where it is.
func TestPendingRemovalsRefusesTheSourceOfAnUnappliedMove(t *testing.T) {
	ctx := context.Background()
	dir, st, write, _ := pendingWorld(t)
	renamed := filepath.Join(dir, "a", "renamed.mkv")
	write(renamed)
	intendOp(t, st, "rename", "rename", renamed, filepath.Join(dir, "a", "renamed-new.mkv"))
	movedDir := filepath.Join(dir, "Folder (2001)")
	inside := filepath.Join(movedDir, "Season 01", "inside.mkv")
	write(inside)
	intendOp(t, st, "move", "move_dir", movedDir, filepath.Join(dir, "Folder (2002)"))
	placedFrom := filepath.Join(dir, "b", "linked.mkv")
	write(placedFrom)
	intendOp(t, st, "place", "place", placedFrom, filepath.Join(dir, "c", "linked.mkv"))

	pending := migrationfiles.NewPendingRemovals(st.WriteQueries())
	for _, path := range []string{renamed, inside} {
		if err := pending.Refuse(ctx, path); !errors.Is(err, migrationfiles.ErrRemovalPending) {
			t.Errorf("Refuse(%q) = %v; want the unapplied move's source refused", path, err)
		}
	}
	if err := pending.Refuse(ctx, placedFrom); err != nil {
		t.Errorf("Refuse(%q) = %v; want a placement's source migrated", placedFrom, err)
	}
}

// A delete whose group has recorded its intent but not committed can still
// commit once the migration releases the writer, and then removes its file
// from under the row the migration wrote. An upgrade in place moves its old
// file aside before it commits, so the file at its path is the keeper.
func TestPendingRemovalsRefusesTheSourceOfAnUncommittedRemoval(t *testing.T) {
	ctx := context.Background()
	dir, st, write, _ := pendingWorld(t)
	removed := filepath.Join(dir, "a", "removed.mkv")
	retired := filepath.Join(dir, "b", "old.mkv")
	keeper := filepath.Join(dir, "c", "upgraded.mkv")
	for _, p := range []string{removed, retired, keeper} {
		write(p)
	}
	intendOp(t, st, "delete", "remove", removed, "")
	intendOp(t, st, "upgrade", "retire", retired, filepath.Join(dir, "b", "new.mkv"))
	intendOp(t, st, "in-place", "retire", keeper, keeper)

	pending := migrationfiles.NewPendingRemovals(st.WriteQueries())
	for _, path := range []string{removed, retired} {
		if err := pending.Refuse(ctx, path); !errors.Is(err, migrationfiles.ErrRemovalPending) {
			t.Errorf("Refuse(%q) = %v; want the uncommitted removal's source refused", path, err)
		}
	}
	if err := pending.Refuse(ctx, keeper); err != nil {
		t.Errorf("Refuse(%q) = %v; want an in-place upgrade's keeper migrated", keeper, err)
	}
}

// An uncommitted placement may still roll back, so refusing its destination
// does not claim a committed removal.
func TestPendingRemovalsDoesNotCallAnUncommittedOpACommittedRemoval(t *testing.T) {
	ctx := context.Background()
	dir, st, write, _ := pendingWorld(t)
	placed := filepath.Join(dir, "placed", "placed.mkv")
	write(placed)
	intendOp(t, st, "place", "place", filepath.Join(dir, "downloads", "placed.mkv"), placed)

	err := migrationfiles.NewPendingRemovals(st.WriteQueries()).Refuse(ctx, placed)
	if !errors.Is(err, migrationfiles.ErrRemovalPending) || strings.Contains(err.Error(), "committed removal") {
		t.Fatalf("Refuse(%q) = %v; want it refused without claiming a committed removal", placed, err)
	}
}

// A distinct hard link of a file a committed delete removes, and a file no
// op names, are migrated without any error.
func TestPendingRemovalsAcceptsAHardLinkAndAnUnrelatedFile(t *testing.T) {
	ctx := context.Background()
	dir, st, write, _ := pendingWorld(t)
	deleted := filepath.Join(dir, "a", "deleted.mkv")
	write(deleted)
	link := filepath.Join(dir, "a", "link.mkv")
	if err := os.Link(deleted, link); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "c", "other.mkv")
	write(other)
	intendOp(t, st, "delete", "remove", deleted, "")
	if _, err := st.WriteQueries().CommitFileOpGroup(ctx, "delete"); err != nil {
		t.Fatal(err)
	}

	pending := migrationfiles.NewPendingRemovals(st.WriteQueries())
	for _, path := range []string{link, other, filepath.Join(dir, "c", "new.mkv")} {
		if err := pending.Refuse(ctx, path); err != nil {
			t.Errorf("Refuse(%q) = %v; want nil", path, err)
		}
	}
}

// A removal that has parked its file in its hold takes it from there once
// replayed, and an upgrade in place restores its held original on a
// rollback: a row the migration wrote at a hold would name nothing.
func TestPendingRemovalsRefusesAFileParkedInTheHoldOfAnOpenOp(t *testing.T) {
	ctx := context.Background()
	dir, st, write, _ := pendingWorld(t)
	removedHold := filepath.Join(dir, "a", ".telecine-source-1", "removed.mkv")
	retiredHold := filepath.Join(dir, "b", ".telecine-source-2", "old.mkv")
	keeper := filepath.Join(dir, "b", "old.mkv")
	for _, p := range []string{removedHold, retiredHold, keeper} {
		write(p)
	}
	for _, op := range []sqlc.InsertFileOpParams{
		{GroupID: "delete", Kind: "remove", Src: filepath.Join(dir, "a", "removed.mkv"), HoldPath: removedHold},
		{GroupID: "in-place", Kind: "retire", Src: keeper, Dst: keeper, HoldPath: retiredHold},
	} {
		op.Seq, op.MediaType, op.MediaID, op.Roots, op.SrcIdentity, op.DstIdentity, op.CreatedAt = 1, "movie", 1, "[]", "{}", "{}", "2026-12-18T00:00:00Z"
		if _, err := st.WriteQueries().InsertFileOp(ctx, op); err != nil {
			t.Fatal(err)
		}
	}
	// The delete committed, so its removal parked the file after the
	// commit; the upgrade in place has not, and can still restore its own.
	if _, err := st.WriteQueries().CommitFileOpGroup(ctx, "delete"); err != nil {
		t.Fatal(err)
	}

	pending := migrationfiles.NewPendingRemovals(st.WriteQueries())
	for _, path := range []string{removedHold, retiredHold} {
		if err := pending.Refuse(ctx, path); !errors.Is(err, migrationfiles.ErrRemovalPending) {
			t.Errorf("Refuse(%q) = %v; want a file parked in an open op's hold refused", path, err)
		}
	}
	if err := pending.Refuse(ctx, keeper); err != nil {
		t.Errorf("Refuse(%q) = %v; want an in-place upgrade's keeper migrated", keeper, err)
	}
}
