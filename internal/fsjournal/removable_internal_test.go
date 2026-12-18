package fsjournal

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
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

// CAP_FOWNER overrides the sticky bit only for an entry whose owner and
// group both map into the caller's user namespace.
func TestTheStickyOverrideNeedsTheEntrysIDsMapped(t *testing.T) {
	const service, other, unmapped = 1000, 2000, 65534
	sticky := fakeInfo{mode: fs.ModeDir | fs.ModeSticky | 0o777, st: &syscall.Stat_t{Uid: other}}
	nsMap := "0 100000 65536"
	caller := stickyCaller{euid: service, overrides: true, mapped: func(uid, gid uint32) bool {
		return idMapped(nsMap, uid, unmapped) && idMapped(nsMap, gid, unmapped)
	}}
	for _, c := range []struct {
		name     string
		uid, gid uint32
		want     bool
	}{
		{"an entry whose IDs map", other, other, true},
		{"an entry whose group does not map", other, unmapped, false},
		{"an entry whose owner does not map", unmapped, other, false},
	} {
		entry := fakeInfo{mode: 0o644, st: &syscall.Stat_t{Uid: c.uid, Gid: c.gid}}
		if got := caller.mayRemove(sticky, entry); got != c.want {
			t.Errorf("%s: removal allowed = %v, want %v", c.name, got, c.want)
		}
	}
	initial := "         0          0 4294967295\n"
	if !idMapped(initial, unmapped, unmapped) || !idMapped(initial, 0, unmapped) {
		t.Error("the initial namespace maps every ID")
	}
	for _, bad := range []string{"", "0 0", "x 0 1"} {
		if idMapped(bad, 0, unmapped) {
			t.Errorf("map %q must map nothing", bad)
		}
	}
}

// An overflow ID that could not be read may be any ID the namespace map
// covers, so only a map of every ID proves an ID mapped.
func TestAnUnknownOverflowIDMapsOnlyUnderTheFullMap(t *testing.T) {
	const custom = 1500 // the namespace's overflow, which could not be read
	nsMap := "0 100000 65536"
	if mapsID(nsMap, custom, 0, false) || mapsID(nsMap, 1000, 0, false) {
		t.Error("an ID under a partial map counted as mapped with the overflow ID unknown")
	}
	if !mapsID(nsMap, 1000, custom, true) || mapsID(nsMap, custom, custom, true) {
		t.Error("a known overflow ID: want 1000 mapped and the overflow ID unmapped")
	}
	full := "0 0 4294967295"
	if !mapsID(full, custom, 0, false) || !mapsID(full, 0, 0, false) {
		t.Error("the initial namespace maps every ID, overflow known or not")
	}
}

func TestAFailedFlagCheckNamesTheEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.mkv")
	_, err := flagged(path)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("flagged of an entry that cannot be checked = %v; want an error naming %q", err, path)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("flagged error = %v; want it to wrap the cause", err)
	}
}
