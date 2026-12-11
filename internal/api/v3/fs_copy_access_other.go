//go:build !linux && !darwin

package v3

import (
	"errors"
	"fmt"
	"os"
)

func verifyMovieCopyAccess(_, _ *os.File) error {
	return fmt.Errorf("ownership and ACL verification is unavailable on this platform: %w", errors.ErrUnsupported)
}
