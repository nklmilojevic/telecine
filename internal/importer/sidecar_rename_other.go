//go:build !linux && !darwin && !windows

package importer

import "errors"

func renameSidecarNoReplace(_, _ string) error {
	return errors.ErrUnsupported
}
