package jobs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// writesJobs matches SQL that changes download_jobs rows.
// The table name may be quoted, as SQLite allows.
var writesJobs = regexp.MustCompile(`(?is)\b(update(\s+or\s+\w+)?|insert\s+(or\s+\w+\s+)?into|replace\s+into|delete\s+from)\s+["'\x60\[]?download_jobs\b`)

// writingQueries are the only named queries allowed to write download_jobs:
// creation in a starting state, the compare-and-set of a transition, the
// details a job shows, a grab's adoption of the external job a poll made
// for its item, which must not touch its lifecycle, and the queue ID a job
// is given once.
var writingQueries = []string{"CreateDownloadJob", "TransitionDownloadJob", "SetDownloadJobDetails", "SetDownloadJobPlan", "AdoptExternalDownloadJobAsGrab", "SetDownloadJobQueueID", "SetDownloadJobWireID"}

// lifecycleQueries may write the lifecycle columns; the others may not.
var lifecycleQueries = []string{"CreateDownloadJob", "TransitionDownloadJob"}

// displayColumns are what each non-lifecycle writer may assign, and all it
// may do is one UPDATE of download_jobs.
var displayColumns = map[string][]string{
	"SetDownloadJobDetails": {"client_download_id", "movie_id", "series_id", "episode_ids", "season_number", "release_title",
		"protocol", "indexer", "quality_json", "size", "output_path", "status_messages", "updated_at"},
	"SetDownloadJobPlan": {"plan_json", "updated_at"},
	"AdoptExternalDownloadJobAsGrab": {"origin", "movie_id", "series_id", "episode_ids", "season_number", "release_title",
		"indexer", "quality_json", "grab_json", "updated_at"},
	"SetDownloadJobQueueID": {"queue_id"},
	"SetDownloadJobWireID":  {"wire_id"},
}

// displayUpdate is the only statement shape a non-lifecycle writer may
// have: UPDATE download_jobs SET <assignments> WHERE ...
var displayUpdate = regexp.MustCompile(`(?is)^\s*update\s+download_jobs\s+set\s+(.*?)\s+where\s+[^;]*;?\s*$`)

// assignment is one "column = ?", "column = sqlc.arg(name)" (or narg) or
// "column = 'literal'" of a SET list.
var assignment = regexp.MustCompile(`(?i)^\s*([a-z_]+)\s*=\s*(\?|sqlc\.n?arg\(\w+\)|'[a-z_]*')\s*$`)

// sqlViolations lists the named queries in a sqlc query file that write
// download_jobs without being one of writingQueries, and the
// non-lifecycle writers that do anything but assign their display columns.
// A display writer is held to its shape whatever its SQL looks like.
func sqlViolations(src string) []string {
	var out []string
	for _, stmt := range strings.Split(src, "-- name: ")[1:] {
		name, _, _ := strings.Cut(stmt, " ")
		if columns, ok := displayColumns[name]; ok {
			if !onlyAssigns(stmt, columns) {
				out = append(out, name)
			}
			continue
		}
		if writesJobs.MatchString(stmt) && !slices.Contains(lifecycleQueries, name) {
			out = append(out, name)
		}
	}
	return out
}

// onlyAssigns reports whether stmt, a named query with its header and
// comment lines, is one UPDATE of download_jobs assigning only columns.
func onlyAssigns(stmt string, columns []string) bool {
	var body []string
	for i, line := range strings.Split(stmt, "\n") {
		if i == 0 || strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		body = append(body, line)
	}
	m := displayUpdate.FindStringSubmatch(strings.Join(body, "\n"))
	if m == nil {
		return false
	}
	for _, a := range strings.Split(m[1], ",") {
		col := assignment.FindStringSubmatch(a)
		if col == nil || !slices.Contains(columns, strings.ToLower(col[1])) {
			return false
		}
	}
	return true
}

// goViolations reports whether Go source outside this package and the
// generated queries writes download_jobs: by SQL, or by naming one of the
// writing queries, called or not (a method value is a call later). src is
// a Go file or, for the scanner's own tests, statements.
func goViolations(src string) []string {
	out := writesJobs.FindAllString(src, -1)
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if err != nil {
		file, err = parser.ParseFile(fset, "", "package p\nfunc _() {\n"+src+"\n}\n", parser.SkipObjectResolution)
	}
	if err != nil {
		return append(out, "unparseable Go: "+err.Error())
	}
	ast.Inspect(file, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && slices.Contains(writingQueries, sel.Sel.Name) {
			out = append(out, "."+sel.Sel.Name)
		}
		return true
	})
	return out
}

// Only this package changes a download job's state, and only through
// TransitionDownloadJob: no other query, SQL string or caller writes one.
func TestOnlyThisPackageWritesDownloadJobs(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	queries, err := filepath.Glob(filepath.Join(root, "internal", "store", "queries", "*.sql"))
	if err != nil || len(queries) == 0 {
		t.Fatalf("no query files: %v", err)
	}
	for _, path := range queries {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bad := sqlViolations(string(b)); len(bad) > 0 {
			t.Errorf("%s: queries %v write download_jobs; only %v may", path, bad, writingQueries)
		}
	}
	allowed := []string{filepath.Join(root, "internal", "jobs"), filepath.Join(root, "internal", "store", "sqlc")}
	checked := 0
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if slices.Contains(allowed, path) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			checked++
			if bad := goViolations(string(b)); len(bad) > 0 {
				t.Errorf("%s writes download_jobs (%v); use internal/jobs", path, bad)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if checked < 100 {
		t.Fatalf("checked only %d Go files; the walk is not seeing the tree", checked)
	}
}

// The scanners catch the writes they are meant to.
func TestTheSingleWriterCheckCatchesOtherWriters(t *testing.T) {
	sql := "-- name: CreateDownloadJob :one\nINSERT INTO download_jobs (x) VALUES (?);\n\n" +
		"-- name: ForceImported :exec\nUPDATE download_jobs SET state = 'imported' WHERE id = ?;\n\n" +
		"-- name: Purge :exec\ndelete  from\n download_jobs;\n\n" +
		"-- name: SetDownloadJobDetails :exec\nUPDATE download_jobs SET release_title = ?, state = ? WHERE id = ?;\n\n" +
		"-- name: ListLiveDownloadJobs :many\nSELECT * FROM download_jobs;\n"
	if got := sqlViolations(sql); !slices.Equal(got, []string{"ForceImported", "Purge", "SetDownloadJobDetails"}) {
		t.Errorf("sql violations %v, want ForceImported, Purge and the details update that sets state", got)
	}
	for _, bad := range []string{
		"-- name: Sneak :exec\nUPDATE OR IGNORE download_jobs SET state = 'imported';\n",
		"-- name: SetDownloadJobDetails :exec\nUPDATE download_jobs SET (release_title, state) = (?, ?) WHERE id = ?;\n",
		"-- name: SetDownloadJobDetails :exec\nDELETE FROM download_jobs WHERE id = ?;\n",
		"-- name: SetDownloadJobPlan :exec\nUPDATE download_jobs SET plan_json = ?, removal = 'user' WHERE id = ?;\n",
		"-- name: SetDownloadJobDetails :exec\nUPDATE \"download_jobs\" SET release_title = ?, state = ? WHERE id = ?;\n",
		"-- name: SetDownloadJobPlan :exec\nUPDATE main.download_jobs SET plan_json = ?, state = ? WHERE id = ?;\n",
		"-- name: Sneak :exec\nUPDATE \"download_jobs\" SET state = 'imported';\n",
		"-- name: Sneak :exec\nDELETE FROM `download_jobs`;\n",
	} {
		if got := sqlViolations(bad); len(got) != 1 {
			t.Errorf("sql violations of %q = %v, want one", bad, got)
		}
	}
	good := "-- name: SetDownloadJobPlan :execrows\n-- The plan.\nUPDATE download_jobs SET plan_json = ?, updated_at = ? WHERE id = ?;\n"
	if got := sqlViolations(good); len(got) != 0 {
		t.Errorf("the plan update was reported: %v", got)
	}
	for _, src := range []string{
		"db.ExecContext(ctx, `UPDATE download_jobs SET state = ?`, s)",
		"_, err := q.TransitionDownloadJob(ctx, p)",
		"q.CreateDownloadJob(ctx, p)",
		"`INSERT OR REPLACE INTO download_jobs`",
		"db.ExecContext(ctx, `UPDATE OR IGNORE download_jobs SET state = ?`, s)",
	} {
		if len(goViolations(src)) == 0 {
			t.Errorf("missed a write in %q", src)
		}
	}
	// A method value is caught by the AST walk, not by a parse failure.
	if got := goViolations("write := q.TransitionDownloadJob\n_, err := write(ctx, p)"); !slices.Equal(got, []string{".TransitionDownloadJob"}) {
		t.Errorf("the method value gave %v, want .TransitionDownloadJob", got)
	}
	if bad := goViolations("q.GetDownloadJob(ctx, id) // SELECT * FROM download_jobs"); len(bad) != 0 {
		t.Errorf("a read was reported as a write: %v", bad)
	}
}

// A display writer may bind its values by name; what it assigns is still
// checked column by column.
func TestADisplayWriterMayBindByName(t *testing.T) {
	named := "-- name: SetDownloadJobPlan :execrows\nUPDATE download_jobs SET plan_json = sqlc.arg(plan_json), updated_at = sqlc.narg(updated_at) WHERE id = sqlc.arg(id);\n"
	if got := sqlViolations(named); len(got) != 0 {
		t.Errorf("a plan update binding by name was reported: %v", got)
	}
	state := "-- name: SetDownloadJobPlan :execrows\nUPDATE download_jobs SET plan_json = sqlc.arg(plan_json), state = sqlc.arg(state) WHERE id = sqlc.arg(id);\n"
	if got := sqlViolations(state); len(got) != 1 {
		t.Errorf("a plan update setting state by name = %v, want it reported", got)
	}
}
