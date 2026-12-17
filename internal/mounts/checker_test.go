package mounts

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewCheckerSupportsThisPlatform(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	info, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	checker, err := NewChecker(root, info)
	if err != nil {
		t.Fatalf("initialize mount boundary checker: %v", err)
	}
	child := filepath.Join(root, "child")
	if err := os.WriteFile(child, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "missing"), dangling); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{child, dangling} {
		entry, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if same, err := checker.SameMount(p, entry); !same || err != nil {
			t.Fatalf("SameMount(%q) = %v, %v; want it on the root's mount", p, same, err)
		}
	}
}
