package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const PendingAPIKeyRotationSetting = "pending_api_key_rotation"

var ErrAPIKeyRotationPending = errors.New("an API key rotation is already pending; restart to reconcile it")

// CheckNoPendingAPIKeyRotationInFile checks an offline database without creating or migrating it.
// The caller must hold the database serving lock until it finishes the guarded operation.
func CheckNoPendingAPIKeyRotationInFile(ctx context.Context, dbPath string) error {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return err
	}
	if _, err := os.Stat(absPath); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", buildSQLiteDSN(absPath, true))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	var hasSettings bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'settings' COLLATE NOCASE)`).Scan(&hasSettings); err != nil {
		return err
	}
	if !hasSettings {
		return nil
	}
	return CheckNoPendingAPIKeyRotation(ctx, sqlc.New(db))
}

// CheckNoPendingAPIKeyRotation must run in the same write transaction as any guarded online setting update.
func CheckNoPendingAPIKeyRotation(ctx context.Context, q *sqlc.Queries) error {
	_, err := q.GetSetting(ctx, PendingAPIKeyRotationSetting)
	switch {
	case err == nil:
		return ErrAPIKeyRotationPending
	case errors.Is(err, sql.ErrNoRows):
		return nil
	default:
		return err
	}
}
