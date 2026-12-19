package importer

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/nklmilojevic/telecine/internal/organizer"
)

// A subtitle is installed beside a video that kept its own name only when
// its name fits both the organizer's name and full path limits.
func TestSidecarsThatDoNotFitBesideAVideoAreLeft(t *testing.T) {
	short, long := sidecarMatch{source: "/dl/a.srt", tail: ".srt"}, sidecarMatch{source: "/dl/a.en.srt", tail: ".en.srt"}
	deep := "/tv"
	for len(deep) < organizer.MaxFilePathBytes-200 {
		deep += "/" + strings.Repeat("d", 100)
	}
	for _, tc := range []struct {
		name, video string
	}{
		{name: "name limit", video: "/tv/Show/Season 1/" + strings.Repeat("n", organizer.MaxFileNameBytes-len(".mkv")) + ".mkv"},
		{name: "path limit", video: deep + "/" + strings.Repeat("n", organizer.MaxFilePathBytes-len(deep)-len("/.mkv")) + ".mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fit, unfit := fitSidecars(tc.video, ".mkv", []sidecarMatch{short, long})
			if len(fit) != 1 || fit[0] != short || len(unfit) != 1 || unfit[0] != long {
				t.Fatalf("fit = %v, unfit = %v; want only %q to fit", fit, unfit, short.tail)
			}
		})
	}
}

// A sidecar path of the usable path length fits; one byte more, which Linux
// refuses with ENAMETOOLONG because PATH_MAX counts the terminating NUL, does
// not.
func TestSidecarPathsFitTheUsablePathLength(t *testing.T) {
	deep := "/tv"
	for len(deep) < organizer.MaxFilePathBytes-200 {
		deep += "/" + strings.Repeat("d", 100)
	}
	tail := ".en.srt"
	for _, tc := range []struct {
		pathLen int
		fits    bool
	}{{4095, true}, {4096, false}} {
		stem := deep + "/" + strings.Repeat("n", tc.pathLen-len(deep)-len("/")-len(tail))
		fit, _ := fitSidecars(stem+".mkv", ".mkv", []sidecarMatch{{source: "/dl/a.en.srt", tail: tail}})
		if got := len(fit) == 1; got != tc.fits {
			t.Fatalf("a %d-byte sidecar path fits = %v, want %v", len(stem+tail), got, tc.fits)
		}
	}
	if runtime.GOOS == "linux" {
		// Below a child of the test's own directory that is not there, the
		// only answer for a path the kernel accepts is that it is missing.
		base := filepath.Join(t.TempDir(), "missing")
		for n, want := range map[int]error{4095: fs.ErrNotExist, 4096: syscall.ENAMETOOLONG} {
			p := base
			for n-len(p) >= 4 {
				p += "/a"
			}
			p += "/" + strings.Repeat("a", n-len(p)-1)
			if len(p) != n {
				t.Fatalf("probe path is %d bytes, want %d", len(p), n)
			}
			if _, err := os.Lstat(p); !errors.Is(err, want) {
				t.Fatalf("lstat of a %d-byte path = %v, want %v", n, err, want)
			}
		}
	}
}
