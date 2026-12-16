// Package invariants checks the file and download lifecycle invariants of
// STABILITY_PLAN.md against a database and the directories it manages. It only
// reads: nothing in this package writes to the database or the disk.
package invariants

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
)

// Invariant names one invariant from STABILITY_PLAN.md.
type Invariant string

const (
	// I1: every catalog row points at a file that exists with the recorded identity.
	I1CatalogMatchesDisk Invariant = "I1"
	// I2: a file is deleted only after the file that supersedes it is in place.
	I2VerifiedKeeper Invariant = "I2"
	// I3: a download is removed from its client only with proof of a complete import.
	I3RemovalProof Invariant = "I3"
	// I4: after recovery there are no open file operations and no leftover files.
	I4RecoveryComplete Invariant = "I4"
	// I5: running recovery twice changes nothing the second time.
	I5RecoveryIdempotent Invariant = "I5"
	// I6: ambiguity never leads to a destructive step.
	I6AmbiguityKeeps Invariant = "I6"
)

// Violation is one observed breach of an invariant.
type Violation struct {
	Invariant Invariant `json:"invariant"`
	// Subject is the path, setting key or download the violation is about.
	Subject string `json:"subject"`
	Detail  string `json:"detail"`
}

func (v Violation) String() string {
	return fmt.Sprintf("%s %s: %s", v.Invariant, v.Subject, v.Detail)
}

// Input describes what to check besides the catalog.
type Input struct {
	// Roots are directories to scan for leftover transient files, in addition
	// to every root folder recorded in the database. Download directories and
	// the recycle bin belong here.
	Roots []string
	// Keepers are contents that must never disappear. The store does not
	// record them; a caller that knows which media it owns supplies them.
	Keepers []Keeper
	// Removals are client removals observed outside the store. Each must be
	// backed by a complete import of the same client generation.
	Removals []ClientRemoval
}

// Keeper is a media content that must survive somewhere under the roots.
type Keeper struct {
	Name   string
	SHA256 string
	// SupersededBy names a content whose catalogued presence allows this one
	// to be gone, as when an upgrade replaces a library file.
	SupersededBy string
}

// ClientRemoval is one removal of a download from its client.
type ClientRemoval struct {
	ClientID   int64
	DownloadID string
	// Generation identifies the client item that was removed, as
	// download.Generation names it; "" when the client did not report one.
	Generation string
}

// Check returns every violation of I1–I4 and I6 it can observe. I5 needs two
// observations; see Snapshot and Diff.
func Check(ctx context.Context, db *sql.DB, in Input) ([]Violation, error) {
	catalog, err := loadCatalog(ctx, db)
	if err != nil {
		return nil, err
	}
	roots, err := scanRoots(ctx, db, in.Roots)
	if err != nil {
		return nil, err
	}
	ops, err := loadOpenOperations(ctx, db)
	if err != nil {
		return nil, err
	}

	var out []Violation
	out = append(out, checkCatalog(catalog)...)
	out = append(out, checkPendingCleanupKeepers(ctx, ops.cleanups)...)
	keepers, err := checkKeepers(in.Keepers, catalog, roots)
	if err != nil {
		return nil, err
	}
	out = append(out, keepers...)
	removals, err := CheckRemovals(ctx, db, in.Removals)
	if err != nil {
		return nil, err
	}
	out = append(out, removals...)
	out = append(out, ops.violations()...)
	out = append(out, roots.leftovers()...)
	sortViolations(out)
	return out, nil
}

func sortViolations(vs []Violation) {
	slices.SortFunc(vs, func(a, b Violation) int {
		return cmp.Or(cmp.Compare(a.Invariant, b.Invariant), cmp.Compare(a.Subject, b.Subject), cmp.Compare(a.Detail, b.Detail))
	})
}
