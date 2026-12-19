// Command testbodies checks that a change weakens no test. It hashes the
// body of every Test, Fuzz, Benchmark and Example function (and TestMain)
// in the *_test.go files of a git revision and of the working tree, and
// fails when a test of the base is missing, its body changed, or it no
// longer builds on a platform it built on. A test moved to another file or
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
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/doc"
	"go/parser"
	"go/printer"
	"go/scanner"
	"go/token"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
)

// fn is one top-level function of a test file: its package directory, its
// declared package (p and p_test share a directory), its name (with
// receiver for methods), the hash of its body (and of an example's expected
// output), whether that body is empty, and the platforms its file builds on.
type fn struct {
	dir, pkg, name, hash string
	// kind is what go test runs it as (testKind), "" for a helper.
	kind  string
	test  bool
	empty bool
	runs  uint32
}

// runsWherever reports whether c runs on every platform o ran on. A test
// moved into a _windows file or behind a narrower build constraint is not
// the same test.
func (o fn) runsWherever(c fn) bool { return o.runs&^c.runs == 0 }

func (f fn) key() string { return f.dir + ":" + f.pkg + "." + f.name }

// renameKey is what a test keeps when it is renamed: its package, its kind
// (a Test renamed to a Benchmark no longer runs under go test) and its body.
func (f fn) renameKey() string { return f.dir + ":" + f.pkg + " " + f.kind + " " + f.hash }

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

// fromRevision reads every *_test.go file of a git revision. Paths come
// NUL-separated so git neither quotes nor escapes them.
func fromRevision(rev string) ([]fn, error) {
	out, err := exec.Command("git", "ls-tree", "-rz", "--name-only", rev).Output()
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", rev, err)
	}
	var all []fn
	for _, name := range strings.Split(string(out), "\x00") {
		if !isTestFile(name) {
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

// fromWorkingTree reads, from disk, every *_test.go file under root that git
// tracks or would track. Ignored files are not tests of the change, and a
// tracked file deleted from disk is absent.
func fromWorkingTree(root string) ([]fn, error) {
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate").Output()
	if err != nil {
		return nil, fmt.Errorf("list working tree: %w", err)
	}
	var all []fn
	for _, name := range strings.Split(string(out), "\x00") {
		if !isTestFile(name) {
			continue
		}
		file := filepath.Join(root, filepath.FromSlash(name))
		// go test ./... does not descend into a symbolic link: a file
		// below a folder replaced by one is gone. The root may be one.
		if below, err := belowSymlink(root, name); err != nil {
			return nil, err
		} else if below {
			continue
		}
		// A tracked file deleted from disk, replaced by a directory, or
		// below a folder replaced by a file, is gone.
		if info, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || err == nil && info.IsDir() {
			continue
		} else if err != nil {
			return nil, err
		}
		src, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		fns, err := parseFile(path.Dir(name), name, src)
		if err != nil {
			return nil, err
		}
		all = append(all, fns...)
	}
	return all, nil
}

// belowSymlink reports whether a folder on the slash-separated path name,
// below root, is a symbolic link. A folder that is missing or not a folder
// is left to the caller, which finds the file gone.
func belowSymlink(root, name string) (bool, error) {
	dir := root
	parts := strings.Split(path.Dir(name), "/")
	if path.Dir(name) == "." {
		parts = nil
	}
	for _, part := range parts {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return true, nil
		}
		if !info.IsDir() {
			return false, nil
		}
	}
	return false, nil
}

// isTestFile reports whether the slash-separated path is a Go test file that
// go test ./... can see: go ignores testdata directories and files and
// directories whose names begin with "." or "_".
func isTestFile(name string) bool {
	if !strings.HasSuffix(name, "_test.go") {
		return false
	}
	if dir := path.Dir(name); dir != "." {
		for _, part := range strings.Split(dir, "/") {
			if part == "testdata" || strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") {
				return false
			}
		}
	}
	base := path.Base(name)
	return !strings.HasPrefix(base, ".") && !strings.HasPrefix(base, "_")
}

// platforms are the supported builds a test file can run on: Linux and
// macOS on amd64 and arm64, with and without cgo, and each with the race
// detector, as make test and CI run go test -race, except Linux race builds
// without cgo, which go test refuses. Each has the experiments the
// toolchain enables by default for its target and its architecture's
// baseline feature level, as go sets them when neither GOEXPERIMENT nor
// GOAMD64/GOARM64 is set.
var platforms = sync.OnceValues(func() ([]build.Context, error) {
	var out []build.Context
	for _, goos := range []string{"linux", "darwin"} {
		for _, goarch := range []string{"amd64", "arm64"} {
			tags, err := defaultToolTags(goos, goarch)
			if err != nil {
				return nil, err
			}
			for _, cgo := range []bool{true, false} {
				for _, race := range []bool{false, true} {
					if goos == "linux" && race && !cgo {
						// go test -race on Linux needs cgo: no such build.
						continue
					}
					ctx := build.Default
					ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = goos, goarch, cgo
					ctx.BuildTags, ctx.ToolTags, ctx.ReleaseTags = nil, tags, build.Default.ReleaseTags
					if race {
						ctx.BuildTags = []string{"race"}
					}
					out = append(out, ctx)
				}
			}
		}
	}
	return out, nil
})

// defaultToolTags are the tool tags of a goos/goarch build: the
// goexperiment tags the go command reports for the target with
// GOEXPERIMENT unset (they differ by target and by toolchain), and the
// architecture's baseline feature level.
func defaultToolTags(goos, goarch string) ([]string, error) {
	cmd := exec.Command("go", "list", "-f", `{{join context.ToolTags " "}}`, "unsafe")
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "GOEXPERIMENT=", "GOFLAGS=")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list the tool tags of %s/%s: %w", goos, goarch, err)
	}
	var tags []string
	for _, tag := range strings.Fields(string(out)) {
		if strings.HasPrefix(tag, "goexperiment.") {
			tags = append(tags, tag)
		}
	}
	return append(tags, baselineLevel[goarch]), nil
}

// baselineLevel is the feature tag of an architecture's lowest level,
// which every build of it satisfies.
var baselineLevel = map[string]string{"amd64": "amd64.v1", "arm64": "arm64.v8.0"}

// eligibility is the set of platforms, one bit each, whose go test compiles
// the file: its name suffix (_linux, _arm64) and its build constraints.
func eligibility(name string, src []byte) (uint32, error) {
	all, err := platforms()
	if err != nil {
		return 0, err
	}
	var set uint32
	for i, ctx := range all {
		ctx.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(src)), nil }
		ok, err := ctx.MatchFile(path.Dir(name), path.Base(name))
		if err != nil {
			return 0, fmt.Errorf("match %s: %w", name, err)
		}
		if ok {
			set |= 1 << i
		}
	}
	return set, nil
}

func parseFile(dir, name string, src []byte) ([]fn, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	runs, err := eligibility(name, src)
	if err != nil {
		return nil, err
	}
	outputs := make(map[string]string)
	for _, ex := range doc.Examples(file) {
		outputs["Example"+ex.Name] = fmt.Sprintf("output %q empty %t unordered %t", ex.Output, ex.EmptyOutput, ex.Unordered)
	}
	var out []fn
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		h, err := bodyHash(fset, fd.Body)
		if err != nil {
			return nil, fmt.Errorf("print %s.%s: %w", name, fd.Name.Name, err)
		}
		if fd.Recv == nil && testKind(fd.Name.Name) == "Example" {
			h.Write([]byte(outputs[fd.Name.Name]))
		}
		kind := ""
		if fd.Recv == nil {
			kind = testKind(fd.Name.Name)
		}
		if kind == "Main" && !takesTestingM(fd) {
			// go test runs a TestMain that takes a *testing.T as a test.
			kind = "Test"
		}
		out = append(out, fn{
			dir: dir, pkg: file.Name.Name, name: funcName(fd), hash: hex.EncodeToString(h.Sum(nil)[:8]),
			kind: kind, test: kind != "", empty: len(fd.Body.List) == 0, runs: runs,
		})
	}
	return out, nil
}

// bodyHash hashes the tokens of the printed body, so layout (blank lines,
// line breaks, comments) does not count and every token and statement
// boundary does.
func bodyHash(fset *token.FileSet, body *ast.BlockStmt) (hash.Hash, error) {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, body); err != nil {
		return nil, err
	}
	h := sha256.New()
	var sc scanner.Scanner
	file := token.NewFileSet().AddFile("", -1, buf.Len())
	sc.Init(file, buf.Bytes(), nil, 0)
	// A separator just before a closing bracket is layout: go/printer
	// writes a trailing comma, and the scanner a semicolon, when the
	// bracket goes on its own line.
	var pending []string
	for {
		_, tok, lit := sc.Scan()
		if tok == token.EOF {
			for _, p := range pending {
				_, _ = h.Write([]byte(p))
			}
			return h, nil
		}
		if tok == token.SEMICOLON {
			lit = ";"
		}
		line := fmt.Sprintf("%d %q\n", tok, lit)
		switch tok {
		case token.COMMA, token.SEMICOLON:
			pending = append(pending, line)
			continue
		case token.RPAREN, token.RBRACE, token.RBRACK:
			pending = nil
		}
		for _, p := range pending {
			_, _ = h.Write([]byte(p)) // a hash.Hash never fails to write
		}
		pending = nil
		_, _ = h.Write([]byte(line))
	}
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

// takesTestingM reports whether fd's one parameter is a *testing.M, as the
// package's startup hook takes.
func takesTestingM(fd *ast.FuncDecl) bool {
	params := fd.Type.Params.List
	if len(params) != 1 || len(params[0].Names) > 1 {
		return false
	}
	star, ok := params[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch typ := star.X.(type) {
	case *ast.Ident:
		// testing dot-imported.
		return typ.Name == "M"
	case *ast.SelectorExpr:
		return typ.Sel.Name == "M"
	default:
		return false
	}
}

// testKind is the prefix that makes name a Go test, benchmark, fuzz test or
// example, "Main" for TestMain, or "" when it is none of them. A TestMain
// is the package's startup hook only when it takes a *testing.M
// (parseFile).
func testKind(name string) string {
	if name == "TestMain" {
		// The package's test hook, not a test: it belongs to its test
		// binary.
		return "Main"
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

// compare matches every test of old to at most one test of cur, in one
// matching that preserves as many as it can: unchanged at the same key
// (kept), intact by name, kind and body elsewhere (moved), or by package,
// test kind and non-empty body under another name (renamed), each still
// running on every platform it ran on. Only then are the same-key
// differences matched, which are changes. A test of cur left unmatched is
// added.
func compare(old, cur []fn) report {
	old, cur = coalesce(old), coalesce(cur)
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
		tests = append(tests, o)
	}
	// An intact test stays at its key unless giving it up lets another
	// test of the base go somewhere. A package's TestMain hook sets up its
	// own test binary: it never moves.
	intact := func(o, c fn) bool {
		return c.test && c.hash == o.hash && c.kind == o.kind && o.runsWherever(c) && (o.kind != "Main" || c.dir == o.dir)
	}
	// A rename keeps the package, the kind and a non-empty body.
	renamed := func(o, c fn) bool {
		return c.test && !c.empty && c.renameKey() == o.renameKey() && o.runsWherever(c)
	}
	// One matching for keeps, moves and renames, so none takes what another
	// test needs when it has somewhere else to go: the same key first, then
	// the same name elsewhere, then a rename.
	candidates := func(o fn) []int {
		return slices.Concat(curByKey[o.key()], curByTest[o.name+" "+o.hash], curByBody[o.renameKey()])
	}
	// Tests that can stay at their key choose first, so one only moves to
	// make room; then tests whose name is gone, so a test edited in place
	// at its key does not take the rename of an identical twin.
	rank := func(o fn) int {
		switch {
		case slices.ContainsFunc(curByKey[o.key()], func(i int) bool { return intact(o, cur[i]) }):
			return 0
		case !slices.ContainsFunc(curByKey[o.key()], func(i int) bool { return cur[i].test }):
			return 1
		default:
			return 2
		}
	}
	slices.SortStableFunc(tests, func(a, b fn) int { return rank(a) - rank(b) })
	var unrenamed []fn
	matches := matchAll(tests, candidates, func(o, c fn) bool { return intact(o, c) || renamed(o, c) }, cur, used)
	for k, o := range tests {
		i, ok := matches[k]
		switch {
		case !ok:
			unrenamed = append(unrenamed, o)
		case cur[i].key() == o.key():
			r.kept++
		case cur[i].name == o.name:
			r.moved = append(r.moved, o.key()+" -> "+cur[i].dir+":"+cur[i].pkg)
		default:
			r.renamed = append(r.renamed, o.key()+" -> "+cur[i].key())
		}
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

// coalesce joins the declarations of one function that platform files
// split, the same key, kind and body on disjoint platforms, into one that
// runs on all of theirs. Declarations whose platforms overlap stay apart.
func coalesce(fns []fn) []fn {
	out := make([]fn, 0, len(fns))
	same := make(map[string][]int)
	for _, f := range fns {
		id := f.key() + " " + f.kind + " " + f.hash
		i := slices.IndexFunc(same[id], func(i int) bool { return out[i].runs&f.runs == 0 })
		if i < 0 {
			same[id] = append(same[id], len(out))
			out = append(out, f)
			continue
		}
		out[same[id][i]].runs |= f.runs
	}
	return out
}

// matchAll pairs as many of olds as it can, each with one unused test of
// cur among its candidates that ok accepts, and marks those used. No pair
// takes a test another old needs when that one has no other: earlier olds
// keep what they were given unless another free test lets them give it up.
func matchAll(olds []fn, candidates func(fn) []int, ok func(o, c fn) bool, cur []fn, used []bool) map[int]int {
	owner := make(map[int]int) // cur index -> old index
	var try func(k int, seen map[int]bool) bool
	try = func(k int, seen map[int]bool) bool {
		// A free test first: one already given to another old is taken
		// only when none is left.
		for _, i := range candidates(olds[k]) {
			if _, taken := owner[i]; !taken && !used[i] && !seen[i] && ok(olds[k], cur[i]) {
				seen[i] = true
				owner[i] = k
				return true
			}
		}
		for _, i := range candidates(olds[k]) {
			if used[i] || seen[i] || !ok(olds[k], cur[i]) {
				continue
			}
			seen[i] = true
			if prev, taken := owner[i]; !taken || try(prev, seen) {
				owner[i] = k
				return true
			}
		}
		return false
	}
	for k := range olds {
		try(k, make(map[int]bool))
	}
	out := make(map[int]int, len(owner))
	for i, k := range owner {
		out[k] = i
		used[i] = true
	}
	return out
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
