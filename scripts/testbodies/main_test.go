package main

import (
	"os"
	"os/exec"
	"path/filepath"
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
		"ExampleQueue": true, "Examples": false, "helper": false, "TestMain": true,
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
		"changed": r.changed, "removed": r.removed, "added": r.added, "moved": r.moved, "renamed": r.renamed, "helpers": r.helpers,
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
	checkReport(t, r, 0, map[string][]string{
		"removed": {"a:p.TestEmpty", "a:p.TestReplaced"},
		"added":   {"a:p.TestNewEmpty", "a:p.TestOld", "b:p.TestElsewhere"},
		"renamed": {"a:p.TestOld -> a:p.TestNew"},
	})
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

func TestARenameNeverCrossesIntoTheExternalTestPackage(t *testing.T) {
	old := parse(t, "a", "package p\n\nimport \"testing\"\n\nfunc TestOld(t *testing.T) { t.Log(\"x\") }\n")
	cur := parse(t, "a", "package p_test\n\nimport \"testing\"\n\nfunc TestNew(t *testing.T) { t.Log(\"x\") }\n")
	checkReport(t, compare(old, cur), 0, map[string][]string{
		"removed": {"a:p.TestOld"},
		"added":   {"a:p_test.TestNew"},
	})
}

func TestAnEditInPlaceDoesNotStealTheRenameOfAnIdenticalTwin(t *testing.T) {
	old := parse(t, "a", `package p

import "testing"

func TestA(t *testing.T) { t.Log("x") }

func TestB(t *testing.T) { t.Log("x") }
`)
	cur := parse(t, "a", `package p

import "testing"

func TestA(t *testing.T) { t.Log("edited") }

func TestC(t *testing.T) { t.Log("x") }
`)
	checkReport(t, compare(old, cur), 0, map[string][]string{
		"changed": {"a:p.TestA"},
		"renamed": {"a:p.TestB -> a:p.TestC"},
	})
}

func TestBlankLinesBetweenStatementsChangeNothing(t *testing.T) {
	old := parse(t, "a", "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {\n\tt.Log(1)\n\tt.Log(2)\n}\n")
	cur := parse(t, "a", "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {\n\tt.Log(1)\n\n\t// why\n\tt.Log(2)\n}\n")
	checkReport(t, compare(old, cur), 1, nil)
	joined := parse(t, "a", "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {\n\tt.Log(1, 2)\n}\n")
	checkReport(t, compare(old, joined), 0, map[string][]string{"changed": {"a:p.TestX"}})
}

func TestAnExampleIsComparedWithItsExpectedOutput(t *testing.T) {
	example := func(directive string) []fn {
		return parse(t, "a", "package p\n\nimport \"fmt\"\n\nfunc ExampleQueue() {\n\tfmt.Println(\"a\")\n"+directive+"}\n")
	}
	runnable := example("\t// Output: a\n")
	checkReport(t, compare(runnable, example("\t// Output:\n\t// a\n")), 1, nil)
	for name, directive := range map[string]string{
		"removed":   "",
		"edited":    "\t// Output: b\n",
		"unordered": "\t// Unordered output: a\n",
	} {
		t.Run(name, func(t *testing.T) {
			checkReport(t, compare(runnable, example(directive)), 0, map[string][]string{"changed": {"a:p.ExampleQueue"}})
		})
	}
}

func TestATestThatStopsRunningOnASupportedPlatformIsNotKept(t *testing.T) {
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n"
	at := func(name, src string) []fn {
		t.Helper()
		fns, err := parseFile(filepath.Dir(name), name, []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		return fns
	}
	old := at("a/x_test.go", src)
	checkReport(t, compare(old, at("a/x_windows_test.go", src)), 0, map[string][]string{"changed": {"a:p.TestX"}})
	checkReport(t, compare(old, at("a/x_test.go", "//go:build linux\n\n"+src)), 0, map[string][]string{"changed": {"a:p.TestX"}})
	checkReport(t, compare(old, at("b/x_darwin_test.go", src)), 0, map[string][]string{"removed": {"a:p.TestX"}, "added": {"b:p.TestX"}})
	checkReport(t, compare(old, at("b/x_test.go", "//go:build unix\n\n"+src)), 0, map[string][]string{"moved": {"a:p.TestX -> b:p"}})
	checkReport(t, compare(at("a/x_linux_test.go", src), old), 1, nil)
}

func TestARemovedTestMainIsRemoved(t *testing.T) {
	old := parse(t, "a", "package p\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) { os.Exit(m.Run()) }\n")
	checkReport(t, compare(old, parse(t, "a", "package p\n")), 0, map[string][]string{"removed": {"a:p.TestMain"}})
}

func gitRepo(t *testing.T) (string, func(args ...string)) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	return dir, git
}

func write(t *testing.T, name, src string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

func names(fns []fn) []string {
	var out []string
	for _, f := range fns {
		out = append(out, f.key())
	}
	slices.Sort(out)
	return out
}

func TestARevisionsTestFileWithANonASCIINameIsRead(t *testing.T) {
	dir, git := gitRepo(t)
	write(t, filepath.Join(dir, "a", "fïlm_test.go"), "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n")
	git("add", ".")
	git("commit", "-qm", "x")
	t.Chdir(dir)
	fns, err := fromRevision("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(fns), []string{"a:p.TestX"}; !slices.Equal(got, want) {
		t.Errorf("tests = %v, want %v", got, want)
	}
}

func TestTheWorkingTreeLeavesOutIgnoredAndDeletedFiles(t *testing.T) {
	dir, git := gitRepo(t)
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n"
	write(t, filepath.Join(dir, ".gitignore"), "audit/\n")
	write(t, filepath.Join(dir, "a", "x_test.go"), src)
	git("add", ".")
	git("commit", "-qm", "x")
	if err := os.Remove(filepath.Join(dir, "a", "x_test.go")); err != nil {
		t.Fatal(err)
	}
	// A path go test would see: only git's ignore rules leave it out.
	write(t, filepath.Join(dir, "audit", "a", "x_test.go"), src)
	write(t, filepath.Join(dir, "b", "y_test.go"), strings.Replace(src, "TestX", "TestY", 1))
	write(t, filepath.Join(dir, "b", "testdata", "z_test.go"), strings.Replace(src, "TestX", "TestZ", 1))
	fns, err := fromWorkingTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(fns), []string{"b:p.TestY"}; !slices.Equal(got, want) {
		t.Errorf("tests = %v, want %v", got, want)
	}
}

// go test ./... skips directories and files whose names begin with "." or
// "_", so their tests are not tests of the change.
func TestFilesGoTestSkipsAreNotTests(t *testing.T) {
	for name, want := range map[string]bool{
		"x_test.go":                true,
		"a/b/x_test.go":            true,
		"_archive/x_test.go":       false,
		"a/.archive/x_test.go":     false,
		"a/_old/b/x_test.go":       false,
		"a/_x_test.go":             false,
		"a/.x_test.go":             false,
		"a/testdata/x_test.go":     false,
		"a/archive_x/x_test.go":    true,
		"a/b.c/x_test.go":          true,
		"a/node_modules/x_test.go": true,
	} {
		if got := isTestFile(name); got != want {
			t.Errorf("isTestFile(%q) = %v, want %v", name, got, want)
		}
	}
}

// A test kept out of race builds no longer runs where make test and CI run
// it.
func TestATestKeptOutOfRaceBuildsIsNotKept(t *testing.T) {
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n"
	checkReport(t, compare(parse(t, "a", src), parse(t, "a", "//go:build !race\n\n"+src)), 0, map[string][]string{"changed": {"a:p.TestX"}})
}

// Wrapping a call or a literal over several lines changes no token that
// matters: go/printer adds a trailing comma and the line break a semicolon.
func TestATrailingSeparatorBeforeAClosingBracketIsLayout(t *testing.T) {
	test := func(body string) []fn {
		return parse(t, "a", "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {\n"+body+"}\n")
	}
	one := test("\tt.Log(1, []int{2, 3})\n\tif true { t.Log(4) }\n")
	wrapped := test("\tt.Log(\n\t\t1,\n\t\t[]int{\n\t\t\t2,\n\t\t\t3,\n\t\t},\n\t)\n\tif true {\n\t\tt.Log(4)\n\t}\n")
	checkReport(t, compare(one, wrapped), 1, nil)
	checkReport(t, compare(one, test("\tt.Log(1, []int{2})\n\tif true { t.Log(4) }\n")), 0, map[string][]string{"changed": {"a:p.TestX"}})
}

// A package's TestMain belongs to its test binary: moved elsewhere it is
// removed from its package, and it is never taken for a renamed test.
func TestATestMainStaysWithItsPackage(t *testing.T) {
	main := "package p\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) { m.Run() }\n"
	checkReport(t, compare(parse(t, "a", main), parse(t, "b", main)), 0,
		map[string][]string{"removed": {"a:p.TestMain"}, "added": {"b:p.TestMain"}})
	asTest := "package p\n\nimport \"testing\"\n\nfunc TestX(m *testing.M) { m.Run() }\n"
	checkReport(t, compare(parse(t, "a", main), parse(t, "a", asTest)), 0,
		map[string][]string{"removed": {"a:p.TestMain"}, "added": {"a:p.TestX"}})
	checkReport(t, compare(parse(t, "a", main), parse(t, "a", main)), 1, nil)
}

// Two moved twins each find a destination that runs where they ran, in
// whichever order they and the destinations are listed.
func TestAFlexibleMoveDoesNotTakeTheOnlyDestinationAnotherNeeds(t *testing.T) {
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n"
	at := func(name string) []fn {
		t.Helper()
		fns, err := parseFile(filepath.Dir(name), name, []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		return fns
	}
	linux, darwin := at("a/x_linux_test.go"), at("b/x_darwin_test.go")
	toLinux, toAny := at("c/x_linux_test.go"), at("d/x_test.go")
	want := map[string][]string{"moved": {"a:p.TestX -> c:p", "b:p.TestX -> d:p"}}
	for _, old := range [][]fn{slices.Concat(linux, darwin), slices.Concat(darwin, linux)} {
		for _, cur := range [][]fn{slices.Concat(toAny, toLinux), slices.Concat(toLinux, toAny)} {
			checkReport(t, compare(old, cur), 0, want)
		}
	}
}

// A tracked test file replaced on disk by a directory of the same name is
// a removed file, not a read error.
func TestATestFileReplacedByADirectoryIsGone(t *testing.T) {
	dir, git := gitRepo(t)
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n"
	write(t, filepath.Join(dir, "a", "x_test.go"), src)
	write(t, filepath.Join(dir, "a", "y_test.go"), strings.Replace(src, "TestX", "TestY", 1))
	git("add", ".")
	git("commit", "-qm", "x")
	if err := os.Remove(filepath.Join(dir, "a", "x_test.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "a", "x_test.go"), 0o755); err != nil {
		t.Fatal(err)
	}
	fns, err := fromWorkingTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(fns), []string{"a:p.TestY"}; !slices.Equal(got, want) {
		t.Errorf("tests = %v, want %v", got, want)
	}
}

// Every amd64 build has amd64.v1 and every arm64 build arm64.v8.0: a test
// behind their negation runs on neither.
func TestATestOffTheBaselineArchitectureLevelIsNotKept(t *testing.T) {
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n"
	for _, tag := range []string{"!amd64.v1", "!arm64.v8.0"} {
		checkReport(t, compare(parse(t, "a", src), parse(t, "a", "//go:build "+tag+"\n\n"+src)), 0, map[string][]string{"changed": {"a:p.TestX"}})
	}
	checkReport(t, compare(parse(t, "a", src), parse(t, "a", "//go:build amd64.v1 || arm64.v8.0\n\n"+src)), 1, nil)
}

// A TestMain taking *testing.T is a test go test runs; one taking
// *testing.M is the package's startup hook. Turning one into the other is
// not keeping it, whatever its body.
func TestATestMainTestIsNotTheStartupHook(t *testing.T) {
	asTest := "package p\n\nimport \"testing\"\n\nfunc TestMain(_ *testing.T) {}\n"
	asHook := "package p\n\nimport \"testing\"\n\nfunc TestMain(_ *testing.M) {}\n"
	checkReport(t, compare(parse(t, "a", asTest), parse(t, "a", asHook)), 0, map[string][]string{"changed": {"a:p.TestMain"}})
	checkReport(t, compare(parse(t, "a", asHook), parse(t, "a", asTest)), 0, map[string][]string{"changed": {"a:p.TestMain"}})
	checkReport(t, compare(parse(t, "a", asTest), parse(t, "a", asTest)), 1, nil)
	// As a test it may move like any other.
	checkReport(t, compare(parse(t, "a", asTest), parse(t, "b", asTest)), 0, map[string][]string{"moved": {"a:p.TestMain -> b:p"}})
}

// A test kept at its key gives that key up when another test of the base
// can go nowhere else and it can: both are preserved.
func TestAKeptTestMovesWhenThatPreservesAnother(t *testing.T) {
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n"
	at := func(name string) []fn {
		t.Helper()
		fns, err := parseFile(filepath.Dir(name), name, []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		return fns
	}
	old := slices.Concat(at("a/x_linux_test.go"), at("b/x_darwin_test.go"))
	cur := slices.Concat(at("a/x_test.go"), at("c/x_linux_test.go"))
	checkReport(t, compare(old, cur), 0, map[string][]string{"moved": {"a:p.TestX -> c:p", "b:p.TestX -> a:p"}})
	// With nothing to preserve, a test stays kept at its key.
	checkReport(t, compare(at("a/x_linux_test.go"), cur), 1, map[string][]string{"added": {"c:p.TestX"}})
}

// A tracked test file whose folder was replaced on disk by a file is gone,
// as one deleted is.
func TestATestFileUnderAFolderReplacedByAFileIsGone(t *testing.T) {
	dir, git := gitRepo(t)
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n"
	write(t, filepath.Join(dir, "a", "b", "x_test.go"), src)
	write(t, filepath.Join(dir, "a", "y_test.go"), strings.Replace(src, "TestX", "TestY", 1))
	git("add", ".")
	git("commit", "-qm", "x")
	if err := os.RemoveAll(filepath.Join(dir, "a", "b")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "a", "b"), "not a folder")
	fns, err := fromWorkingTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(fns), []string{"a:p.TestY"}; !slices.Equal(got, want) {
		t.Errorf("tests = %v, want %v", got, want)
	}
}

// A move does not take the only rename target another test has: both are
// preserved when a test moves away and another is renamed into its name.
func TestAMoveLeavesTheOnlyRenameTargetToTheTestThatNeedsIt(t *testing.T) {
	test := func(dir, name string) []fn {
		return parse(t, dir, "package p\n\nimport \"testing\"\n\nfunc "+name+"(t *testing.T) { t.Log(\"x\") }\n")
	}
	old := slices.Concat(test("a", "TestX"), test("b", "TestY"))
	cur := slices.Concat(test("b", "TestX"), test("c", "TestX"))
	checkReport(t, compare(old, cur), 0, map[string][]string{"moved": {"a:p.TestX -> c:p"}, "renamed": {"b:p.TestY -> b:p.TestX"}})
}

// A rename of one of two identical tests is that rename alone: the other
// keeps its key, as a free destination is taken before a kept test is
// displaced.
func TestARenameOfOneIdenticalTwinLeavesTheOtherKept(t *testing.T) {
	old := parse(t, "a", `package p

import "testing"

func TestA(t *testing.T) { t.Log("x") }

func TestB(t *testing.T) { t.Log("x") }
`)
	cur := parse(t, "a", `package p

import "testing"

func TestA(t *testing.T) { t.Log("x") }

func TestC(t *testing.T) { t.Log("x") }
`)
	checkReport(t, compare(old, cur), 1, map[string][]string{"renamed": {"a:p.TestB -> a:p.TestC"}})
}

// go test -race on Linux needs cgo: a Linux test without cgo that leaves
// race builds runs everywhere it ran.
func TestALinuxTestWithoutCgoMayLeaveRaceBuilds(t *testing.T) {
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n"
	checkReport(t, compare(parse(t, "a", "//go:build linux && !cgo\n\n"+src), parse(t, "a", "//go:build linux && !cgo && !race\n\n"+src)), 1, nil)
}

// go test ./... does not descend into a symbolic link: tests in a tracked
// package directory replaced by a link to a copy of it are gone.
func TestTestsBelowADirectoryReplacedByASymlinkAreGone(t *testing.T) {
	dir, git := gitRepo(t)
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n"
	write(t, filepath.Join(dir, "a", "b", "x_test.go"), src)
	write(t, filepath.Join(dir, "a", "y_test.go"), strings.Replace(src, "TestX", "TestY", 1))
	git("add", ".")
	git("commit", "-qm", "x")
	elsewhere := filepath.Join(t.TempDir(), "b")
	write(t, filepath.Join(elsewhere, "x_test.go"), src)
	if err := os.RemoveAll(filepath.Join(dir, "a", "b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(dir, "a", "b")); err != nil {
		t.Fatal(err)
	}
	fns, err := fromWorkingTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(fns), []string{"a:p.TestY"}; !slices.Equal(got, want) {
		t.Errorf("tests = %v, want %v", got, want)
	}
	// The working tree's root may itself be a link.
	link := filepath.Join(t.TempDir(), "repo")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if fns, err = fromWorkingTree(link); err != nil {
		t.Fatal(err)
	}
	if got, want := names(fns), []string{"a:p.TestY"}; !slices.Equal(got, want) {
		t.Errorf("tests through a linked root = %v, want %v", got, want)
	}
}

// The experiments the toolchain enables by default for a target are on in
// its builds: a test behind one of them runs there, and narrowing it to
// Linux loses its macOS builds.
func TestATestBehindADefaultExperimentIsNarrowedLikeAnyOther(t *testing.T) {
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n"
	old := parse(t, "a", "//go:build goexperiment.jsonv2\n\n"+src)
	if old[0].runs == 0 {
		t.Fatal("a test behind goexperiment.jsonv2 runs nowhere")
	}
	checkReport(t, compare(old, parse(t, "a", "//go:build goexperiment.jsonv2 && linux\n\n"+src)), 0, map[string][]string{"changed": {"a:p.TestX"}})
	checkReport(t, compare(old, parse(t, "a", src)), 1, nil)
}

// A test split into one declaration per platform file, each with the same
// body, runs everywhere it ran; a split that leaves a platform out, or
// whose variants differ, does not keep it.
func TestATestSplitAcrossPlatformFilesIsKept(t *testing.T) {
	src := "package p\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n"
	at := func(name, src string) []fn {
		t.Helper()
		fns, err := parseFile(filepath.Dir(name), name, []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		return fns
	}
	old := at("a/x_test.go", src)
	split := slices.Concat(at("a/x_linux_test.go", src), at("a/x_darwin_test.go", src))
	checkReport(t, compare(old, split), 1, nil)
	// And back again.
	checkReport(t, compare(split, old), 1, nil)
	partial := slices.Concat(at("a/x_linux_test.go", src), at("a/x_darwin_test.go", "//go:build amd64\n\n"+src))
	checkReport(t, compare(old, partial), 0, map[string][]string{"changed": {"a:p.TestX"}})
	edited := slices.Concat(at("a/x_linux_test.go", src), at("a/x_darwin_test.go", strings.Replace(src, `"x"`, `"y"`, 1)))
	checkReport(t, compare(old, edited), 0, map[string][]string{"changed": {"a:p.TestX"}, "added": {"a:p.TestX"}})
}

// A TestMain whose file dot-imports testing takes a *M: it is the
// package's startup hook all the same, and stays with its package.
func TestADotImportedTestMainIsTheStartupHook(t *testing.T) {
	main := "package p\n\nimport . \"testing\"\n\nfunc TestMain(m *M) { m.Run() }\n"
	checkReport(t, compare(parse(t, "a", main), parse(t, "b", main)), 0,
		map[string][]string{"removed": {"a:p.TestMain"}, "added": {"b:p.TestMain"}})
}
