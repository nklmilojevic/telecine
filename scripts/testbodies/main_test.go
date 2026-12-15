package main

import (
	"slices"
	"strings"
	"testing"
)

func parse(t *testing.T, dir, src string) []fn {
	t.Helper()
	fns, err := parseFile(dir, dir+"/x_test.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return fns
}

const base = `package p

import "testing"

func helper() int { return 1 }

func TestKept(t *testing.T) { if helper() != 1 { t.Fatal("no") } }

func TestWeakened(t *testing.T) { if helper() != 1 { t.Fatal("no") } }

func TestDropped(t *testing.T) {}

func TestMoved(t *testing.T) { t.Log("moved") }
`

func TestAWeakenedOrRemovedTestFailsAndAMovedOneDoesNot(t *testing.T) {
	head := parse(t, "a", `package p

import "testing"

func helper() int { return 2 }

// A comment and new formatting change nothing.
func TestKept(t *testing.T) {
	if helper() != 1 {
		t.Fatal("no")
	}
}

func TestWeakened(t *testing.T) {}

func TestNew(t *testing.T) {}
`)
	head = append(head, parse(t, "b", `package p

import "testing"

func TestMoved(t *testing.T) { t.Log("moved") }
`)...)
	r := compare(parse(t, "a", base), head)
	if r.kept != 1 {
		t.Errorf("kept = %d, want 1", r.kept)
	}
	for name, got := range map[string][]string{
		"changed": r.changed, "removed": r.removed, "added": r.added, "moved": r.moved, "helpers": r.helpers,
	} {
		want := map[string][]string{
			"changed": {"a:p.TestWeakened"}, "removed": {"a:p.TestDropped"}, "added": {"a:p.TestNew"},
			"moved": {"a:p.TestMoved -> b:p"}, "helpers": {"a:p.helper"},
		}[name]
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
}

func TestOnlyTestFunctionsAreTests(t *testing.T) {
	for name, want := range map[string]bool{
		"TestX": true, "Test": true, "Testify": false, "FuzzParse": true, "BenchmarkPoll": true,
		"ExampleQueue": true, "Examples": false, "helper": false, "TestMain": false,
	} {
		if got := isTestName(name); got != want {
			t.Errorf("isTestName(%q) = %v, want %v", name, got, want)
		}
	}
}

func checkReport(t *testing.T, r report, kept int, want map[string][]string) {
	t.Helper()
	if r.kept != kept {
		t.Errorf("kept = %d, want %d", r.kept, kept)
	}
	for name, got := range map[string][]string{
		"changed": r.changed, "removed": r.removed, "added": r.added, "moved": r.moved, "helpers": r.helpers,
	} {
		if !slices.Equal(got, want[name]) {
			t.Errorf("%s = %v, want %v", name, got, want[name])
		}
	}
}

func TestInternalAndExternalTestPackagesAreDistinct(t *testing.T) {
	both := func() []fn {
		return append(
			parse(t, "a", "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"internal\") }\n"),
			parse(t, "a", "package p_test\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"external\") }\n")...)
	}
	checkReport(t, compare(both(), both()), 2, nil)
}

func TestAMoveIsMatchedBeforeAReplacementAtTheOldKey(t *testing.T) {
	old := parse(t, "a", "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n")
	cur := append(
		parse(t, "a", "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"replacement\") }\n"),
		parse(t, "b", "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n")...)
	checkReport(t, compare(old, cur), 0, map[string][]string{"moved": {"a:p.TestX -> b:p"}, "added": {"a:p.TestX"}})
}

func TestADeletedDuplicateIsRemoved(t *testing.T) {
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n"
	old := append(parse(t, "a", src), parse(t, "b", src)...)
	for _, survivor := range []string{"a", "b"} {
		gone := map[string]string{"a": "b", "b": "a"}[survivor]
		checkReport(t, compare(old, parse(t, survivor, src)), 1, map[string][]string{"removed": {gone + ":p.TestX"}})
	}
}

func TestARenameWithinThePackageIsNotRemoved(t *testing.T) {
	old := parse(t, "a", `package p

import "testing"

func TestOld(t *testing.T) { t.Log("x") }

func TestReplaced(t *testing.T) { t.Log("y") }

func TestEmpty(t *testing.T) {}
`)
	cur := append(parse(t, "a", `package p

import "testing"

func TestNew(t *testing.T) { t.Log("x") }

func TestOld(t *testing.T) { t.Log("replacement") }

func TestNewEmpty(t *testing.T) {}
`), parse(t, "b", "package p\n\nimport \"testing\"\n\nfunc TestElsewhere(t *testing.T) { t.Log(\"y\") }\n")...)
	r := compare(old, cur)
	checkReport(t, report{kept: r.kept, changed: r.changed, removed: r.removed, added: r.added, moved: r.moved, helpers: r.helpers}, 0, map[string][]string{
		"removed": {"a:p.TestEmpty", "a:p.TestReplaced"},
		"added":   {"a:p.TestNewEmpty", "a:p.TestOld", "b:p.TestElsewhere"},
	})
	if want := []string{"a:p.TestOld -> a:p.TestNew"}; !slices.Equal(r.renamed, want) {
		t.Errorf("renamed = %v, want %v", r.renamed, want)
	}
	if out := r.String("base"); !strings.Contains(out, "1 renamed") || !strings.Contains(out, "renamed tests:\n  a:p.TestOld -> a:p.TestNew\n") {
		t.Errorf("report does not list the rename:\n%s", out)
	}
}

func TestATestTurnedIntoABenchmarkIsNotARename(t *testing.T) {
	old := parse(t, "a", "package p\n\nimport \"testing\"\n\nfunc check(tb testing.TB) {}\n\nfunc TestCheck(t *testing.T) { check(t) }\n")
	cur := parse(t, "a", "package p\n\nimport \"testing\"\n\nfunc check(tb testing.TB) {}\n\nfunc BenchmarkCheck(t *testing.B) { check(t) }\n")
	r := compare(old, cur)
	checkReport(t, report{kept: r.kept, changed: r.changed, removed: r.removed, added: r.added, moved: r.moved, helpers: r.helpers}, 0, map[string][]string{
		"removed": {"a:p.TestCheck"},
		"added":   {"a:p.BenchmarkCheck"},
	})
	if len(r.renamed) != 0 {
		t.Errorf("renamed = %v, want none", r.renamed)
	}
}
