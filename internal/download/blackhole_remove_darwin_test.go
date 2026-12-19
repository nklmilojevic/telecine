package download

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

// A macOS volume without an exclusive rename answers ENOTSUP (or EINVAL,
// ENOSYS): that is a filesystem without a no-replace rename, for which
// the removal has its fallbacks, not a failed move. EEXIST and other
// errors stay as they are.
func TestAnExclusiveRenameTheVolumeLacksIsUnsupported(t *testing.T) {
	for _, errno := range []unix.Errno{unix.ENOTSUP, unix.EOPNOTSUPP, unix.EINVAL, unix.ENOSYS} {
		if got := noReplaceResult(errno); !errors.Is(got, errors.ErrUnsupported) {
			t.Errorf("%v reads as %v, want errors.ErrUnsupported", errno, got)
		}
	}
	for _, errno := range []unix.Errno{unix.EEXIST, unix.ENOENT, unix.EACCES, unix.EXDEV} {
		if got := noReplaceResult(errno); !errors.Is(got, errno) || errors.Is(got, errors.ErrUnsupported) {
			t.Errorf("%v reads as %v, want it kept", errno, got)
		}
	}
	if got := noReplaceResult(nil); got != nil {
		t.Errorf("success reads as %v", got)
	}
}
