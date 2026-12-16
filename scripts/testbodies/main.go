// Command testbodies checks that a change weakens no test. It hashes the
// body of every Test, Fuzz, Benchmark and Example function in the *_test.go
// files of a git revision and of the working tree, and fails when a test of
// the base is missing or its body changed. A test moved to another file or
// package keeps its hash and passes, as does a test renamed within its
// package. New tests are listed, as are test helpers whose bodies changed,
// for the reviewer to read.
//
//	go run ./scripts/testbodies -base origin/architecture/stability
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// fn is one top-level function of a test file: its package directory, its
// declared package (p and p_test share a directory), its name (with
// receiver for methods), the hash of its printed body and whether that
// body is empty.
type fn struct {
	dir, pkg, name, hash string
	test, empty          bool
}

func (f fn) key() string { return f.dir + ":" + f.pkg + "." + f.name }

// renameKey is what a test keeps when it is renamed: its package, its kind
// (a Test renamed to a Benchmark no longer runs under go test) and its body.
func (f fn) renameKey() string { return f.dir + ":" + f.pkg + " " + testKind(f.name) + " " + f.hash }

func main() {
	base := flag.String("base", "", "git revision to compare the working tree against (required)")
	flag.Parse()
	if *base == "" {
		fmt.Fprintln(os.Stderr, "testbodies: -base is required")
		os.Exit(2)
	}
	old, err := fromRevision(*base)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testbodies:", err)
		os.Exit(2)
	}
	cur, err := fromWorkingTree(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testbodies:", err)
		os.Exit(2)
	}
	r := compare(old, cur)
	if _, err := os.Stdout.WriteString(r.String(*base)); err != nil {
		os.Exit(2)
	}
	if len(r.changed)+len(r.removed) > 0 {
		os.Exit(1)
	}
}

// fromRevision reads every *_test.go file of a git revision.
func fromRevision(rev string) ([]fn, error) {
	out, err := exec.Command("git", "ls-tree", "-r", "--name-only", rev).Output()
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", rev, err)
	}
	var all []fn
	for _, name := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if !strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := exec.Command("git", "show", rev+":"+name).Output()
		if err != nil {
			return nil, fmt.Errorf("read %s:%s: %w", rev, name, err)
		}
		fns, err := parseFile(path.Dir(name), name, src)
		if err != nil {
			return nil, err
		}
		all = append(all, fns...)
	}
	return all, nil
}

// fromWorkingTree reads every *_test.go file under root that git tracks or
// would track.
func fromWorkingTree(root string) ([]fn, error) {
	var all []fn
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(p)
		fns, err := parseFile(path.Dir(rel), rel, src)
		if err != nil {
			return err
		}
		all = append(all, fns...)
		return nil
	})
	return all, err
}

func parseFile(dir, name string, src []byte) ([]fn, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	var out []fn
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		var buf bytes.Buffer
		if err := printer.Fprint(&buf, fset, fd.Body); err != nil {
			return nil, fmt.Errorf("print %s.%s: %w", name, fd.Name.Name, err)
		}
		sum := sha256.Sum256(buf.Bytes())
		out = append(out, fn{
			dir: dir, pkg: file.Name.Name, name: funcName(fd), hash: hex.EncodeToString(sum[:8]),
			test: fd.Recv == nil && isTestName(fd.Name.Name), empty: len(fd.Body.List) == 0,
		})
	}
	return out, nil
}

func funcName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	var buf bytes.Buffer
	_ = printer.Fprint(&buf, token.NewFileSet(), fd.Recv.List[0].Type)
	return "(" + buf.String() + ")." + fd.Name.Name
}

func isTestName(name string) bool { return testKind(name) != "" }

// testKind is the prefix that makes name a Go test, benchmark, fuzz test or
// example, or "" when it is none of them.
func testKind(name string) string {
	if name == "TestMain" {
		return ""
	}
	for _, prefix := range []string{"Test", "Fuzz", "Benchmark", "Example"} {
		if name == prefix || strings.HasPrefix(name, prefix) && !isLower(name[len(prefix):]) {
			return prefix
		}
	}
	return ""
}

func isLower(rest string) bool { return rest != "" && rest[0] >= 'a' && rest[0] <= 'z' }

// report is what changed between two sets of test files.
type report struct {
	changed, removed, added, moved, renamed, helpers []string
	kept                                             int
}

// compare matches every test of old to at most one test of cur: first the
// unchanged ones at the same key, then intact moves by name and body, then
// intact renames by package, test kind and non-empty body, and only then
// the same-key differences, which are changes. A test of cur left
// unmatched is added.
func compare(old, cur []fn) report {
	used := make([]bool, len(cur))
	curByKey := make(map[string][]int)
	curByTest := make(map[string][]int)
	curByBody := make(map[string][]int)
	for i, c := range cur {
		curByKey[c.key()] = append(curByKey[c.key()], i)
		if c.test {
			curByTest[c.name+" "+c.hash] = append(curByTest[c.name+" "+c.hash], i)
		}
		if c.test && !c.empty {
			curByBody[c.renameKey()] = append(curByBody[c.renameKey()], i)
		}
	}
	take := func(candidates []int, ok func(fn) bool) (int, bool) {
		for _, i := range candidates {
			if !used[i] && ok(cur[i]) {
				used[i] = true
				return i, true
			}
		}
		return 0, false
	}
	var r report
	var tests []fn
	for _, o := range old {
		if !o.test {
			at := curByKey[o.key()]
			if len(at) > 0 && !slices.ContainsFunc(at, func(i int) bool { return cur[i].hash == o.hash }) {
				r.helpers = append(r.helpers, o.key())
			}
			continue
		}
		if _, ok := take(curByKey[o.key()], func(c fn) bool { return c.test && c.hash == o.hash }); ok {
			r.kept++
			continue
		}
		tests = append(tests, o)
	}
	var unmoved []fn
	for _, o := range tests {
		if i, ok := take(curByTest[o.name+" "+o.hash], func(fn) bool { return true }); ok {
			r.moved = append(r.moved, o.key()+" -> "+cur[i].dir+":"+cur[i].pkg)
			continue
		}
		unmoved = append(unmoved, o)
	}
	var unrenamed []fn
	for _, o := range unmoved {
		if i, ok := take(curByBody[o.renameKey()], func(fn) bool { return true }); ok {
			r.renamed = append(r.renamed, o.key()+" -> "+cur[i].key())
			continue
		}
		unrenamed = append(unrenamed, o)
	}
	for _, o := range unrenamed {
		if _, ok := take(curByKey[o.key()], func(c fn) bool { return c.test }); ok {
			r.changed = append(r.changed, o.key())
		} else {
			r.removed = append(r.removed, o.key())
		}
	}
	for i, c := range cur {
		if c.test && !used[i] {
			r.added = append(r.added, c.key())
		}
	}
	for _, l := range [][]string{r.changed, r.removed, r.added, r.moved, r.renamed, r.helpers} {
		slices.Sort(l)
	}
	return r
}

func (r report) String(base string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "tests against %s: %d unchanged, %d moved, %d renamed, %d added, %d changed, %d removed\n",
		base, r.kept, len(r.moved), len(r.renamed), len(r.added), len(r.changed), len(r.removed))
	section := func(title string, lines []string) {
		if len(lines) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n%s:\n", title)
		for _, l := range lines {
			fmt.Fprintf(&b, "  %s\n", l)
		}
	}
	section("CHANGED test bodies (not allowed)", r.changed)
	section("REMOVED tests (not allowed)", r.removed)
	section("moved tests", r.moved)
	section("renamed tests", r.renamed)
	section("added tests", r.added)
	section("helpers whose bodies changed (review them)", r.helpers)
	return b.String()
}
