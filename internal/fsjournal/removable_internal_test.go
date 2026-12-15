package fsjournal

import (
	"io/fs"
	"syscall"
	"testing"
	"time"
)

func TestARemovalFromAStickyDirectoryNeedsTheDirectoryOrTheEntry(t *testing.T) {
	const service, other = 1000, 2000
	owned := func(mode fs.FileMode, uid uint32) fs.FileInfo {
		return fakeInfo{mode: mode, st: &syscall.Stat_t{Uid: uid}}
	}
	for _, c := range []struct {
		name      string
		dir, file fs.FileInfo
		caller    stickyCaller
		want      bool
	}{
		{"a shared sticky directory and another account's file", owned(fs.ModeDir|fs.ModeSticky|0o777, other), owned(0o644, other), stickyCaller{euid: service}, false},
		{"the service's own file", owned(fs.ModeDir|fs.ModeSticky|0o777, other), owned(0o644, service), stickyCaller{euid: service}, true},
		{"the service's own sticky directory", owned(fs.ModeDir|fs.ModeSticky|0o777, service), owned(0o644, other), stickyCaller{euid: service}, true},
		{"a directory without the sticky bit", owned(fs.ModeDir|0o777, other), owned(0o644, other), stickyCaller{euid: service}, true},
		{"a process allowed to override the sticky bit", owned(fs.ModeDir|fs.ModeSticky|0o777, other), owned(0o644, other), stickyCaller{euid: service, overrides: true}, true},
		{"root without leave to override the sticky bit", owned(fs.ModeDir|fs.ModeSticky|0o777, other), owned(0o644, other), stickyCaller{euid: 0}, false},
	} {
		if got := c.caller.mayRemove(c.dir, c.file); got != c.want {
			t.Errorf("%s: removal allowed = %v, want %v", c.name, got, c.want)
		}
	}
}

type fakeInfo struct {
	mode fs.FileMode
	st   *syscall.Stat_t
}

func (i fakeInfo) Name() string       { return "entry" }
func (i fakeInfo) Size() int64        { return 0 }
func (i fakeInfo) Mode() fs.FileMode  { return i.mode }
func (i fakeInfo) ModTime() time.Time { return time.Time{} }
func (i fakeInfo) IsDir() bool        { return i.mode.IsDir() }
func (i fakeInfo) Sys() any           { return i.st }
