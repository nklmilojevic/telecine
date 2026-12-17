package scheduler_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The Phase 6 gate (STABILITY_PLAN.md, Phase 6): a download's lifecycle has
// one implementation, and only what differs between a movie and a series is
// the media adapter's. A function named for one media and a lifecycle step
// (pollMovieJob, importTVJob, finishImportedMovie, failTVJob, ...) is a half
// of a pair coming back. The adapters' methods are exempt; every other
// such name must be listed below, keyed by its receiver type and name
// ("Service.name", or the bare name of a function), with why it is not a
// lifecycle half.
var (
	shapeMedia = regexp.MustCompile(`^(?:movie|tv|series|episode)(?:[A-Z0-9_]|$)|Movie|TV|Series|Episode`)
	shapeVerb  = regexp.MustCompile(`(?i)poll|track|import|complet|finish|fail|remove|prove`)
)

var shapeAllowed = map[string]string{
	"Service.RemoveTVQueueItem":                    "public API wrapper of removeQueueItem",
	"WithOnMovieImported":                          "service option: a hook after a movie import",
	"WithOnEpisodesImported":                       "service option: a hook after an episode import",
	"Service.triggerMovieImported":                 "runs the movie import hook",
	"Service.triggerEpisodesImported":              "runs the episode import hook",
	"Service.buildTVImporter":                      "builds the TV importer",
	"Service.proveMovieImport":                     "the movie adapter's settle proof",
	"Service.emitTVImportEffects":                  "the TV adapter's import effects",
	"updateTVStateAfterImport":                     "the TV adapter's decision state after an import",
	"committedTVImport":                            "the TV adapter's import outcome",
	"isBlockedTVImportErr":                         "the TV adapter's block title",
	"hasAlreadyImportedEpisodeFiles":               "the TV adapter's sidecar check",
	"Service.retryFailedTVTargets":                 "the TV adapter's retry searches",
	"Service.validateTVImportFreeSpace":            "a TV-only import check",
	"matchSourceVideoForImportedEpisode":           "a TV-only sidecar check",
	"Service.checkCompletedMovieUpgrade":           "whether a movie file may be replaced, not the completion step",
	"evaluateCompletedTVEpisodeUpgrade":            "whether an episode file may be replaced, not the completion step",
	"Service.validateCompletedTVUpgradeCandidates": "whether episode files may be replaced, not the completion step",
}

func TestSchedulerHasOneLifecycle(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := make(map[string]bool)
	var halves []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || !shapeMedia.MatchString(fd.Name.Name) || !shapeVerb.MatchString(fd.Name.Name) || adapterMethod(fd) {
				continue
			}
			key := declKey(fd)
			if reason, ok := shapeAllowed[key]; ok {
				if strings.TrimSpace(reason) == "" {
					t.Errorf("shapeAllowed lists %s without a reason", key)
				}
				seen[key] = true
				continue
			}
			halves = append(halves, fset.Position(fd.Pos()).String()+": "+fd.Name.Name)
		}
	}
	if len(halves) > 0 {
		slices.Sort(halves)
		t.Errorf("functions named for one media and a lifecycle step; move the difference into movieAdapter/tvAdapter and share the step, or list the name in shapeAllowed with why it is not a lifecycle half:\n\t%s",
			strings.Join(halves, "\n\t"))
	}
	for name := range shapeAllowed {
		if !seen[name] {
			t.Errorf("shapeAllowed lists %s, which no longer exists; remove it", name)
		}
	}
}

// declKey names a declaration in shapeAllowed: its receiver type, pointer
// or not, and its name; a function's bare name.
func declKey(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	recv := fd.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	// A generic receiver, Runner[T] or Pair[K, V], is its type's name.
	switch g := recv.(type) {
	case *ast.IndexExpr:
		recv = g.X
	case *ast.IndexListExpr:
		recv = g.X
	}
	if id, ok := recv.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}

func adapterMethod(fd *ast.FuncDecl) bool {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return false
	}
	recv := fd.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	id, ok := recv.(*ast.Ident)
	return ok && (id.Name == "movieAdapter" || id.Name == "tvAdapter")
}

// A method of a generic receiver and a function of the same name have
// different keys, so neither inherits the other's exemption.
func TestDeclKeyKeepsGenericReceivers(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "generic.go", `package p
type Runner[T any] struct{}
type Pair[K comparable, V any] struct{}
func (r *Runner[T]) run() {}
func (p Pair[K, V]) run() {}
func run() {}
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok {
			keys = append(keys, declKey(fd))
		}
	}
	if want := []string{"Runner.run", "Pair.run", "run"}; !slices.Equal(keys, want) {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
}
