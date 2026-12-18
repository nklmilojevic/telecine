package store_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/store"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestFileOpQueriesTrackGroupsThroughCommitAndFinish(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	q := s.WriteQueries()
	insert := func(group string, seq int64, mediaType string, mediaID int64) sqlc.FileOp {
		t.Helper()
		row, err := q.InsertFileOp(ctx, sqlc.InsertFileOpParams{
			GroupID: group, Seq: seq, MediaType: mediaType, MediaID: mediaID,
			Kind: "place", Src: "/s", Dst: "/d", SrcIdentity: "{}", DstIdentity: "{}",
			CreatedAt: "2026-01-01T00:00:00Z",
		})
		if err != nil {
			t.Fatalf("insert %s/%d: %v", group, seq, err)
		}
		if row.Status != "intent" || row.FinishedAt.Valid {
			t.Fatalf("new op = %+v, want an open intent", row)
		}
		return row
	}
	b2 := insert("b", 2, "movie", 1)
	a1 := insert("a", 1, "series", 1)
	b1 := insert("b", 1, "movie", 1)
	insert("c", 1, "movie", 2)
	if _, err := q.InsertFileOp(ctx, sqlc.InsertFileOpParams{
		GroupID: "b", Seq: 1, MediaType: "movie", MediaID: 1,
		Kind: "place", Src: "/s", Dst: "/d", SrcIdentity: "{}", DstIdentity: "{}",
		CreatedAt: "2026-01-01T00:00:00Z",
	}); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("a repeated seq within group b = %v, want a uniqueness violation", err)
	}

	n, err := q.CommitFileOpGroup(ctx, "b")
	if err != nil || n != 2 {
		t.Fatalf("commit group b = %d, %v", n, err)
	}
	if n, err := q.CommitFileOpGroup(ctx, "b"); err != nil || n != 0 {
		t.Fatalf("second commit of group b = %d, %v; want zero updates", n, err)
	}
	if n, err := q.MarkFileOpDone(ctx, sqlc.MarkFileOpDoneParams{FinishedAt: sql.NullString{String: "x", Valid: true}, ID: a1.ID}); err != nil || n != 0 {
		t.Fatalf("marking an uncommitted intent done = %d, %v; want zero updates", n, err)
	}
	if n, err := q.SetFileOpDstIdentity(ctx, sqlc.SetFileOpDstIdentityParams{DstIdentity: `{"size":42}`, ID: a1.ID}); err != nil || n != 1 {
		t.Fatalf("recording an intent's identity = %d, %v; want one update", n, err)
	}
	if rows, err := q.ListFileOpsByGroup(ctx, "a"); err != nil || len(rows) != 1 || rows[0].DstIdentity != `{"size":42}` {
		t.Fatalf("recorded identity = %+v, %v", rows, err)
	}
	if n, err := q.SetFileOpDstIdentity(ctx, sqlc.SetFileOpDstIdentityParams{DstIdentity: "{}", ID: 9999}); err != nil || n != 0 {
		t.Fatalf("recording a missing op's identity = %d, %v; want zero updates", n, err)
	}
	if n, err := q.SetFileOpDstIdentity(ctx, sqlc.SetFileOpDstIdentityParams{DstIdentity: "{}", ID: b1.ID}); err != nil || n != 0 {
		t.Fatalf("recording an applied op's identity = %d, %v; want zero updates", n, err)
	}

	open, err := q.ListOpenFileOps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := opKeys(open); got != "a1:intent b1:applied b2:applied c1:intent" {
		t.Fatalf("open ops = %s", got)
	}
	movie1, err := q.ListOpenFileOpsForMedia(ctx, sqlc.ListOpenFileOpsForMediaParams{MediaType: "movie", MediaID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got := opKeys(movie1); got != "b1:applied b2:applied" {
		t.Fatalf("open ops for movie 1 = %s", got)
	}

	finished := sql.NullString{String: "2026-01-02T00:00:00Z", Valid: true}
	if n, err := q.MarkFileOpDone(ctx, sqlc.MarkFileOpDoneParams{FinishedAt: finished, ID: b1.ID}); err != nil || n != 1 {
		t.Fatalf("mark done = %d, %v", n, err)
	}
	if n, err := q.AbortFileOp(ctx, sqlc.AbortFileOpParams{FinishedAt: finished, ID: a1.ID}); err != nil || n != 1 {
		t.Fatalf("abort = %d, %v", n, err)
	}
	if n, err := q.AbortFileOp(ctx, sqlc.AbortFileOpParams{FinishedAt: finished, ID: b1.ID}); err != nil || n != 0 {
		t.Fatalf("abort of finished op = %d, %v; want zero updates", n, err)
	}
	open, err = q.ListOpenFileOps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := opKeys(open); got != "b2:applied c1:intent" {
		t.Fatalf("open ops after finishing = %s", got)
	}
	movie1, err = q.ListOpenFileOpsForMedia(ctx, sqlc.ListOpenFileOpsForMediaParams{MediaType: "movie", MediaID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got := opKeys(movie1); got != "b2:applied" {
		t.Fatalf("open ops for movie 1 after finishing = %s", got)
	}
	aborted, err := q.ListFileOpsByGroup(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if len(aborted) != 1 || aborted[0].Status != "aborted" || aborted[0].FinishedAt != finished {
		t.Fatalf("aborted op = %+v", aborted)
	}
	group, err := q.ListFileOpsByGroup(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	if got := opKeys(group); got != "b1:done b2:applied" || group[0].FinishedAt != finished {
		t.Fatalf("group b = %+v", group)
	}

	if n, err := q.AbortFileOp(ctx, sqlc.AbortFileOpParams{FinishedAt: finished, ID: b2.ID}); err != nil || n != 1 {
		t.Fatalf("abort of applied op = %d, %v; want one update", n, err)
	}
	group, err = q.ListFileOpsByGroup(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	if got := opKeys(group); got != "b1:done b2:aborted" || group[1].FinishedAt != finished {
		t.Fatalf("group b after aborting its applied op = %+v", group)
	}
	if open, err := q.ListOpenFileOps(ctx); err != nil || opKeys(open) != "c1:intent" {
		t.Fatalf("open ops after aborting an applied op = %s, %v", opKeys(open), err)
	}
}

func opKeys(rows []sqlc.FileOp) string {
	out := ""
	for i, r := range rows {
		if i > 0 {
			out += " "
		}
		out += r.GroupID + strconv.FormatInt(r.Seq, 10) + ":" + r.Status
	}
	return out
}

// capturedQuery is a sqlc.DBTX that records the one query run through it
// and fails it, so a test can explain the SQL the application executes.
type capturedQuery struct {
	sqlc.DBTX
	// empty answers a single-row query with no row.
	empty *sql.DB
	query string
	args  []any
}

var errCaptured = errors.New("query captured")

func (c *capturedQuery) QueryContext(_ context.Context, query string, args ...any) (*sql.Rows, error) {
	c.query, c.args = query, args
	return nil, errCaptured
}

func (c *capturedQuery) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.query, c.args = query, args
	return c.empty.QueryRowContext(ctx, `SELECT NULL WHERE 0`)
}

// explainExecuted runs call against a capturing DBTX and returns the query
// plan of the SQL and arguments it ran, failing on any table scan or
// temporary b-tree.
func explainExecuted(t *testing.T, what string, call func(q *sqlc.Queries) error) {
	t.Helper()
	s, _ := openTestStore(t)
	c := capturedQuery{empty: s.ReaderDB()}
	if err := call(sqlc.New(&c)); c.query == "" || err != nil && !errors.Is(err, errCaptured) && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("%s did not run its query: %v", what, err)
	}
	rows, err := s.WriterDB().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+c.query, c.args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, line := range plan {
		// A SELECT of EXISTS terms reads one constant row, not a table.
		if line != "SCAN CONSTANT ROW" && strings.HasPrefix(line, "SCAN") || strings.Contains(line, "TEMP B-TREE") {
			t.Fatalf("%s scans a table:\n%s", what, strings.Join(plan, "\n"))
		}
	}
}

// Completion proofs look up a media's refused source removals on every poll;
// on a long journal history that lookup must seek, not scan file_ops.
func TestRefusedSourceRemovalLookupSeeksAnIndex(t *testing.T) {
	explainExecuted(t, "refused removal lookup", func(q *sqlc.Queries) error {
		_, err := q.ListRefusedSourceRemovalsForMedia(context.Background(), sqlc.ListRefusedSourceRemovalsForMediaParams{MediaType: "series", MediaID: 1})
		return err
	})
}

// Every movie delete or move with files looks up the folders legacy
// recovery kept; that lookup must seek too.
func TestKeptFolderLookupSeeksAnIndex(t *testing.T) {
	explainExecuted(t, "kept folder lookup", func(q *sqlc.Queries) error {
		_, err := q.ListKeptByLegacyRecovery(context.Background(), "movie")
		return err
	})
}

// Failed cleanup and resume ask whether an import ever read a download,
// across every state and generation of its jobs; that must seek too.
func TestImportEvidenceLookupSeeksAnIndex(t *testing.T) {
	explainExecuted(t, "download import evidence lookup", func(q *sqlc.Queries) error {
		_, err := q.DownloadHasFileOps(context.Background(), sqlc.DownloadHasFileOpsParams{ClientID: 1, DownloadID: "ABC"})
		return err
	})
}

// queryPlan returns the plan of the named query in queries/file_ops.sql,
// run for one media.
func queryPlan(t *testing.T, s *store.Store, name string) []string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("queries", "file_ops.sql"))
	if err != nil {
		t.Fatal(err)
	}
	_, block, ok := strings.Cut(string(src), "-- name: "+name+" :many\n")
	if !ok {
		t.Fatalf("query %s not found", name)
	}
	block, _, _ = strings.Cut(block, "\n-- name:")
	var query []string
	for line := range strings.SplitSeq(block, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			query = append(query, line)
		}
	}
	sqlText := regexp.MustCompile(`sqlc\.arg\(\w+\)`).ReplaceAllString(strings.Join(query, "\n"), "?")
	rows, err := s.WriterDB().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+sqlText, "movie", 1)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan
}

// An import retry reads a media's committed placements and the files their
// groups left; on a long journal neither may scan file_ops.
func TestCommittedPlacementLookupsSeekAnIndex(t *testing.T) {
	s, _ := openTestStore(t)
	for _, name := range []string{"ListCommittedFileOpsForMedia", "ListFileOpLeftoversForMedia"} {
		plan := queryPlan(t, s, name)
		for _, line := range plan {
			if strings.HasPrefix(line, "SCAN f") || line == "SCAN file_ops" || strings.HasPrefix(line, "SCAN file_ops ") {
				t.Fatalf("%s scans file_ops:\n%s", name, strings.Join(plan, "\n"))
			}
		}
		if !slices.ContainsFunc(plan, func(line string) bool { return strings.Contains(line, "idx_file_ops_committed") }) {
			t.Fatalf("%s does not use idx_file_ops_committed:\n%s", name, strings.Join(plan, "\n"))
		}
	}
}

func TestLeftoversForMediaComeOnlyFromItsCommittedPlacingGroups(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	groups := []struct {
		id, mediaType string
		mediaID       int64
		kind, status  string
	}{
		{"applied", "movie", 1, "place", "applied"},
		{"done", "movie", 1, "place", "done"},
		{"other-type", "series", 1, "place", "done"},
		{"other-id", "movie", 2, "place", "done"},
		{"intent", "movie", 1, "place", "intent"},
		{"aborted", "movie", 1, "place", "aborted"},
		{"no-place", "movie", 1, "retire", "done"},
	}
	for _, g := range groups {
		if _, err := s.WriterDB().ExecContext(ctx, `INSERT INTO file_ops (group_id, seq, media_type, media_id, kind, place_mode, src, dst,
			hold_path, recycle_to, recycle_identity, roots, src_identity, dst_identity, status, created_at)
			VALUES (?, 1, ?, ?, ?, '', '/dl/'||?, '/lib/'||?, '', '', '', '[]', '{}', '{}', ?, 't0')`,
			g.id, g.mediaType, g.mediaID, g.kind, g.id, g.id, g.status); err != nil {
			t.Fatalf("insert %s: %v", g.id, err)
		}
		if err := s.WriteQueries().InsertFileOpLeftover(ctx, sqlc.InsertFileOpLeftoverParams{GroupID: g.id, Path: "/dl/" + g.id + ".nfo", Identity: "{}"}); err != nil {
			t.Fatalf("insert leftover of %s: %v", g.id, err)
		}
	}
	rows, err := s.ReadQueries().ListFileOpLeftoversForMedia(ctx, sqlc.ListFileOpLeftoversForMediaParams{MediaType: "movie", MediaID: 1})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.GroupID+":"+r.Path)
	}
	if want := []string{"applied:/dl/applied.nfo", "done:/dl/done.nfo"}; !slices.Equal(got, want) {
		t.Fatalf("leftovers %v, want %v", got, want)
	}
}
