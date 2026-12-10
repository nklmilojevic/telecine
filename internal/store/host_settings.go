package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

const PendingAPIKeyRotationSetting = "pending_api_key_rotation"

var ErrAPIKeyRotationPending = errors.New("an API key rotation is already pending; restart to reconcile it")

// CheckNoPendingAPIKeyRotation must run in the same write transaction as any guarded setting update.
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
