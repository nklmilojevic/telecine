package main

import (
	"slices"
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
			"changed": {"a.TestWeakened"}, "removed": {"a.TestDropped"}, "added": {"a.TestNew"},
			"moved": {"a.TestMoved -> b"}, "helpers": {"a.helper"},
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
