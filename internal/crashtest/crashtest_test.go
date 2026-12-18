package crashtest

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/nklmilojevic/telecine/internal/invariants"
)

const expectedFailuresFile = "expected_failures.txt"

var update = flag.Bool("update", false, "rewrite "+expectedFailuresFile+" from this run")

// sitesFile, when set, receives every abort site each scenario's dry run
// reached, one "scenario<TAB>site" line each, sorted, so a change can show
// that no scenario lost an abort point and that renamed sites map one to
// one.
var sitesFile = flag.String("sites", "", "write every scenario's abort sites to this file; needs a full replay of every scenario, without -short or -run")

// reached collects, by scenario, the abort sites enumerate found, and which
// scenarios a full run covers (runnable) and this run replayed at every
// abort point (ran).
var reached = struct {
	sync.Mutex
	sites         map[string][]string
	runnable, ran map[string]bool
}{sites: make(map[string][]string)}

func TestMain(m *testing.M) {
	flag.Parse()
	code := m.Run()
	if *sitesFile != "" && code == 0 {
		if scenarios, sites, err := writeSites(*sitesFile); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		} else {
			fmt.Printf("abort sites: %d scenarios, %d sites, written to %s\n", scenarios, sites, *sitesFile)
		}
	}
	os.Exit(code)
}

// writeSites writes what enumerate reached to path and returns how many
// scenarios reached how many sites.
func writeSites(path string) (scenarios, sites int, _ error) {
	reached.Lock()
	defer reached.Unlock()
	if reached.runnable == nil {
		return 0, 0, fmt.Errorf("not writing %s: TestEveryAbortPointKeepsTheInvariants did not run", path)
	}
	if err := everyScenarioReplayed(reached.runnable, reached.ran); err != nil {
		return 0, 0, fmt.Errorf("not writing %s: %w", path, err)
	}
	var lines []string
	for name, sites := range reached.sites {
		for _, site := range sites {
			lines = append(lines, name+"\t"+site+"\n")
		}
	}
	slices.Sort(lines)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o644); err != nil {
		return 0, 0, fmt.Errorf("write %s: %w", path, err)
	}
	return len(reached.sites), len(lines), nil
}

// failure is one line of the expected-failures list: a scenario, the abort
// site it stopped at, the invariant found violated afterwards and what the
// violation was about.
type failure struct {
	scenario, site, invariant, subject string
}

func (f failure) String() string {
	return strings.Join([]string{f.scenario, f.site, f.invariant, f.subject}, "\t")
}

// siteOf names the abort point at index k (1-based) of steps by its kind and
// detail, numbering repeated visits to the same site. A run that completed
// has site "completed".
func siteOf(steps []Step, k int) string {
	if k == 0 {
		return "completed"
	}
	s := steps[k-1]
	visit := 0
	for _, prior := range steps[:k] {
		if prior == s {
			visit++
		}
	}
	return fmt.Sprintf("%s %s #%d", s.Kind, s.Detail, visit)
}

// normalizeSubject removes the per-run digests in journal names: a
// journal hold's comes from the group ID and operation sequence, and a temp
// file's is random.
func normalizeSubject(s string) string {
	return withoutDigests(s)
}

// TestEveryAbortPointKeepsTheInvariants stops each scenario at every abort
// point it reaches, restarts, and checks the invariants. Violations on today's
// code are listed in expected_failures.txt, each scoped to its abort site and
// subject. The test fails when a scenario violates an invariant at a site not
// on the list, and when a listed violation no longer happens, so the list can
// only shrink.
func TestEveryAbortPointKeepsTheInvariants(t *testing.T) {
	observed := make(map[failure]string)
	// runnable are the scenarios a full run covers; bootstrapping a missing
	// baseline needs every one of them replayed.
	runnable := make(map[string]bool)
	// ran holds scenarios replayed at every abort point; partial those a
	// -run filter or a failure cut short.
	ran := make(map[string]bool)
	partial := make(map[string]bool)
	declared := make(map[string]bool)
	for _, sc := range scenarios() {
		declared[sc.Name] = true
		runnable[sc.Name] = sc.Skip == ""
	}
	for _, sc := range scenarios() {
		t.Run(sc.Name, func(t *testing.T) {
			if sc.Skip != "" {
				t.Skip(sc.Skip)
			}
			if testing.Short() && !sc.Short {
				t.Skip("runs without -short")
			}
			outcomes, complete := enumerate(t, sc)
			ran[sc.Name] = complete
			partial[sc.Name] = !complete
			for _, o := range outcomes {
				for _, v := range o.violations {
					t.Logf("%s: %s", o.site, v)
					f := failure{sc.Name, o.site, string(v.Invariant), normalizeSubject(v.Subject)}
					if _, seen := observed[f]; !seen {
						observed[f] = v.String()
					}
				}
			}
		})
	}

	reached.Lock()
	reached.runnable, reached.ran = runnable, ran
	reached.Unlock()

	if *update {
		if t.Failed() {
			t.Fatalf("not rewriting %s: a scenario did not run to the end", expectedFailuresFile)
		}
		for name, cut := range partial {
			if cut {
				t.Fatalf("not rewriting %s: %s was not replayed at every abort point", expectedFailuresFile, name)
			}
		}
		expected := readExpectedFailures(t)
		if err := canBootstrap(expected, runnable, ran); err != nil {
			t.Fatal(err)
		}
		next, err := updatedBaseline(observed, expected, ran, declared)
		if err != nil {
			t.Fatal(err)
		}
		writeExpectedFailures(t, next)
		return
	}
	unexpected, fixed := compareWithBaseline(observed, readExpectedFailures(t), ran, declared)
	if len(unexpected) > 0 {
		t.Errorf("invariant violations not in %s:\n%s", expectedFailuresFile, strings.Join(unexpected, "\n"))
	}
	if len(fixed) > 0 {
		t.Errorf("listed in %s but no longer happening; delete these lines:\n%s", expectedFailuresFile, strings.Join(fixed, "\n"))
	}
}

// key is what a violation is about, regardless of the abort site that
// reached it.
type key struct {
	scenario, invariant, subject string
}

func (f failure) key() key { return key{f.scenario, f.invariant, f.subject} }

// newKeys returns the observed failures whose (scenario, invariant, subject)
// the baseline never lists at any site. Only these grow the backlog; a known
// violation reached at a renamed abort site is the same violation, and
// -update may record it.
func newKeys(observed map[failure]string, expected map[failure]bool) []string {
	known := make(map[key]bool, len(expected))
	for f := range expected {
		known[f.key()] = true
	}
	var out []string
	for f, example := range observed {
		if !known[f.key()] {
			out = append(out, f.String()+"\n    e.g. "+example)
		}
	}
	slices.Sort(out)
	return out
}

// compareWithBaseline returns observed failures missing from the baseline,
// and baseline entries that no longer hold: those of scenarios that ran but
// no longer fail there, and those of scenarios that no longer exist.
func compareWithBaseline(observed map[failure]string, expected map[failure]bool, ran, declared map[string]bool) (unexpected, fixed []string) {
	for f, example := range observed {
		if !expected[f] {
			unexpected = append(unexpected, f.String()+"\n    e.g. "+example)
		}
	}
	for f := range expected {
		_, still := observed[f]
		if !declared[f.scenario] || (ran[f.scenario] && !still) {
			fixed = append(fixed, f.String())
		}
	}
	slices.Sort(unexpected)
	slices.Sort(fixed)
	return unexpected, fixed
}

// updatedBaseline is what -update writes. With no baseline file yet it
// bootstraps from what this run observed. An existing baseline may only
// shrink: a violation it does not list is refused, never written.
func updatedBaseline(observed map[failure]string, expected map[failure]bool, ran, declared map[string]bool) ([]failure, error) {
	// The list may only lose what it is about; a listed violation reached
	// at a renamed abort site is the same violation.
	if expected != nil {
		if added := newKeys(observed, expected); len(added) > 0 {
			return nil, fmt.Errorf("refusing to add violations of a (scenario, invariant, subject) to %s; fix them instead:\n%s", expectedFailuresFile, strings.Join(added, "\n"))
		}
	}
	return regeneratedBaseline(observed, expected, ran, declared), nil
}

// canBootstrap allows writing a missing baseline only from a run that
// replayed every runnable scenario completely; a filtered or -short run would
// leave violations out and the next full run could never add them.
func canBootstrap(expected map[failure]bool, runnable, ran map[string]bool) error {
	if expected != nil {
		return nil
	}
	if err := everyScenarioReplayed(runnable, ran); err != nil {
		return fmt.Errorf("not creating %s: %w; bootstrap from a full run", expectedFailuresFile, err)
	}
	return nil
}

// everyScenarioReplayed says which runnable scenario, if any, this run did
// not replay at every abort point.
func everyScenarioReplayed(runnable, ran map[string]bool) error {
	for _, name := range slices.Sorted(maps.Keys(runnable)) {
		if runnable[name] && !ran[name] {
			return fmt.Errorf("%s was not replayed", name)
		}
	}
	return nil
}

func TestAPartialRunDoesNotWriteTheSitesReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sites.txt")
	if err := os.WriteFile(path, []byte("full report\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reached.Lock()
	sites, runnable, ran := reached.sites, reached.runnable, reached.ran
	reached.sites = map[string][]string{"a": {"commit x #1"}}
	reached.runnable = map[string]bool{"a": true, "b": true, "skipped": false}
	reached.ran = map[string]bool{"a": true}
	reached.Unlock()
	defer func() {
		reached.Lock()
		reached.sites, reached.runnable, reached.ran = sites, runnable, ran
		reached.Unlock()
	}()
	if _, _, err := writeSites(path); err == nil {
		t.Fatal("wrote the sites of a run that did not replay b")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "full report\n" {
		t.Fatalf("report after a refused write = %q, %v; want it untouched", b, err)
	}
	reached.Lock()
	reached.ran["b"] = true
	reached.sites["b"] = []string{"client_remove ITEM #1"}
	reached.Unlock()
	scenarios, n, err := writeSites(path)
	if err != nil {
		t.Fatalf("a run that replayed every runnable scenario: %v", err)
	}
	if scenarios != 2 || n != 2 {
		t.Errorf("wrote %d scenarios and %d sites, want 2 and 2", scenarios, n)
	}
	want := "a\tcommit x #1\nb\tclient_remove ITEM #1\n"
	if b, err := os.ReadFile(path); err != nil || string(b) != want {
		t.Fatalf("report after a full run = %q, %v; want %q", b, err, want)
	}
}

func TestBootstrappingTheBaselineNeedsEveryScenario(t *testing.T) {
	runnable := map[string]bool{"a": true, "b": true, "skipped": false}
	if err := canBootstrap(nil, runnable, map[string]bool{"a": true}); err == nil {
		t.Fatal("bootstrapped from a run that skipped a runnable scenario")
	}
	if err := canBootstrap(nil, runnable, map[string]bool{"a": true, "b": true}); err != nil {
		t.Fatalf("full run refused: %v", err)
	}
	if err := canBootstrap(map[failure]bool{}, runnable, map[string]bool{}); err != nil {
		t.Fatalf("an existing baseline must not need a full run: %v", err)
	}
}

func TestUpdatingTheBaselineRefusesNewViolationsButBootstrapsAMissingOne(t *testing.T) {
	listed := failure{"movie/upgrade", "completed", "I4", "a"}
	added := failure{"movie/upgrade", "completed", "I4", "b"}
	names := map[string]bool{"movie/upgrade": true}
	if _, err := updatedBaseline(map[failure]string{listed: "", added: ""}, map[failure]bool{listed: true}, names, names); err == nil {
		t.Fatal("update accepted a violation the baseline does not list")
	}
	if _, err := updatedBaseline(map[failure]string{listed: ""}, map[failure]bool{}, names, names); err == nil {
		t.Fatal("update accepted a violation into an existing empty baseline")
	}
	next, err := updatedBaseline(map[failure]string{added: ""}, nil, names, names)
	if err != nil || !slices.Equal(next, []failure{added}) {
		t.Fatalf("bootstrap = %v, %v; want the observed violation", next, err)
	}
	if next, err := updatedBaseline(nil, map[failure]bool{listed: true}, names, names); err != nil || len(next) != 0 {
		t.Fatalf("shrinking = %v, %v; want the fixed entry dropped", next, err)
	}
}

func TestOneListedPostconditionDoesNotMaskAnother(t *testing.T) {
	listed := failure{"tv/download-id-reuse", "completed", string(Postcondition), "imported a.mkv"}
	other := failure{"tv/download-id-reuse", "completed", string(Postcondition), "removed SEV"}
	names := map[string]bool{"tv/download-id-reuse": true}
	unexpected, _ := compareWithBaseline(map[failure]string{listed: "", other: ""}, map[failure]bool{listed: true}, names, names)
	if len(unexpected) != 1 || !strings.HasPrefix(unexpected[0], other.String()) {
		t.Fatalf("unexpected = %v, want only the unlisted postcondition", unexpected)
	}
}

// regeneratedBaseline is the new list for -update: what this run observed,
// plus the old entries of declared scenarios this run filtered out.
func regeneratedBaseline(observed map[failure]string, expected map[failure]bool, ran, declared map[string]bool) []failure {
	keep := slices.Collect(maps.Keys(observed))
	for f := range expected {
		if declared[f.scenario] && !ran[f.scenario] {
			keep = append(keep, f)
		}
	}
	return keep
}

func TestBaselineEntriesOfUndeclaredScenariosAreReportedAndDropped(t *testing.T) {
	gone := failure{"movie/renamed-away", "completed", "I4", "x"}
	filtered := failure{"tv/filtered", "completed", "I4", "y"}
	declared := map[string]bool{"tv/filtered": true}
	_, fixed := compareWithBaseline(nil, map[failure]bool{gone: true, filtered: true}, map[string]bool{}, declared)
	if !slices.Equal(fixed, []string{gone.String()}) {
		t.Fatalf("fixed = %v, want only the entry of the undeclared scenario", fixed)
	}
	kept := regeneratedBaseline(nil, map[failure]bool{gone: true, filtered: true}, map[string]bool{}, declared)
	if !slices.Equal(kept, []failure{filtered}) {
		t.Fatalf("regenerated = %v, want only the filtered but declared scenario kept", kept)
	}
}

func TestOnlyAViolationOfAnUnlistedKeyGrowsTheBaseline(t *testing.T) {
	listed := failure{"tv/upgrade", "remove a #1", "I4", "importer:pending_cleanup:series:1"}
	renamed := listed
	renamed.site = "remove b #1"
	if added := newKeys(map[failure]string{renamed: "example"}, map[failure]bool{listed: true}); len(added) != 0 {
		t.Fatalf("a listed violation at a renamed site counted as new: %v", added)
	}
	names := map[string]bool{listed.scenario: true}
	if next, err := updatedBaseline(map[failure]string{renamed: ""}, map[failure]bool{listed: true}, names, names); err != nil || !slices.Equal(next, []failure{renamed}) {
		t.Fatalf("update with a renamed site = %v, %v; want the new site recorded", next, err)
	}
	for _, grown := range []failure{
		{listed.scenario, listed.site, "I2", listed.subject},
		{listed.scenario, listed.site, listed.invariant, "importer:pending_cleanup:series:2"},
		{"tv/season-pack", listed.site, listed.invariant, listed.subject},
	} {
		added := newKeys(map[failure]string{renamed: "example", grown: "example"}, map[failure]bool{listed: true})
		if len(added) != 1 || !strings.HasPrefix(added[0], grown.String()) {
			t.Fatalf("new key %v reported as %v, want only it", grown, added)
		}
	}
}

func TestAViolationAtANewSiteIsUnexpectedEvenIfTheSameKindIsListed(t *testing.T) {
	listed := failure{"movie/upgrade", "commit importer.(*Importer).updatePendingCleanup #1", "I4", "importer:pending_cleanup:movie:1"}
	moved := listed
	moved.site = "commit scheduler.(*Service).persistDownloadCompletion #1"
	unexpected, fixed := compareWithBaseline(
		map[failure]string{moved: "example"},
		map[failure]bool{listed: true},
		map[string]bool{"movie/upgrade": true},
		map[string]bool{"movie/upgrade": true},
	)
	if len(unexpected) != 1 || !strings.HasPrefix(unexpected[0], moved.String()) || len(fixed) != 1 || fixed[0] != listed.String() {
		t.Fatalf("unexpected = %v, fixed = %v; want the new site unexpected and the listed one fixed", unexpected, fixed)
	}
}

type observedOutcome struct {
	site       string
	violations []invariants.Violation
}

// enumerate runs sc once to count its abort points, then once per abort
// point, requiring every replay to reach the same sites in the same order as
// the dry run.
func enumerate(t *testing.T, sc Scenario) (outcomes []observedOutcome, complete bool) {
	t.Helper()
	ctx := context.Background()
	dry, steps, err := Run(ctx, t.TempDir(), sc, 0)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if dry.RunErr != nil {
		t.Fatalf("scenario fails without a crash: %v", dry.RunErr)
	}
	if sc.NoAbortPoints {
		if len(steps) != 0 {
			t.Fatalf("scenario is meant to change nothing but reached %v", steps)
		}
		recordSites(sc.Name, nil)
		return []observedOutcome{{site: siteOf(steps, 0), violations: dry.Violations}}, true
	}
	if len(steps) == 0 {
		t.Fatal("scenario reached no abort point")
	}
	for _, want := range sc.RequiredSteps {
		if !slices.ContainsFunc(steps, func(s Step) bool { return stepMatches(s, want) }) {
			t.Fatalf("dry run never reached a step matching %q: %v", want, steps)
		}
	}
	for i, s := range steps {
		t.Logf("abort point %d: %s %s", i+1, s.Kind, s.Detail)
	}
	recordSites(sc.Name, steps)
	if sc.RemovesDownload && dry.ClientRemovals == 0 {
		t.Fatal("scenario is meant to remove its download from the client but its dry run never finished a removal")
	}
	outcomes = []observedOutcome{{site: siteOf(steps, 0), violations: dry.Violations}}
	var mu sync.Mutex
	replayed := 0
	t.Run("abort", func(t *testing.T) {
		for k := 1; k <= len(steps); k++ {
			t.Run(strconv.Itoa(k), func(t *testing.T) {
				t.Parallel()
				o, replay, err := Run(ctx, t.TempDir(), sc, k)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(replay, steps[:k]) {
					t.Fatalf("replay reached %v, want the dry run's first %d steps %v", replay, k, steps[:k])
				}
				mu.Lock()
				outcomes = append(outcomes, observedOutcome{site: siteOf(steps, k), violations: o.Violations})
				replayed++
				mu.Unlock()
			})
		}
	})
	return outcomes, replayed == len(steps)
}

// recordSites keeps the abort sites a scenario's dry run reached for -sites.
func recordSites(scenario string, steps []Step) {
	sites := make([]string, 0, len(steps))
	for k := 1; k <= len(steps); k++ {
		sites = append(sites, siteOf(steps, k))
	}
	reached.Lock()
	defer reached.Unlock()
	reached.sites[scenario] = sites
}

func readExpectedFailures(t *testing.T) map[failure]bool {
	t.Helper()
	f, err := os.Open(expectedFailuresFile)
	if os.IsNotExist(err) && *update {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	out := make(map[failure]bool)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 4 {
			t.Fatalf("%s: malformed line %q", expectedFailuresFile, line)
		}
		out[failure{fields[0], fields[1], fields[2], fields[3]}] = true
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func writeExpectedFailures(t *testing.T, fs []failure) {
	t.Helper()
	lines := make([]string, 0, len(fs))
	for _, f := range fs {
		lines = append(lines, f.String())
	}
	slices.Sort(lines)
	header := `# Invariant violations the crash harness finds on today's code. One line per
# scenario, abort site (step kind, detail and visit number, or "completed"),
# violated invariant and subject, separated by tabs. This is the backlog for
# Phases 3–5 of STABILITY_PLAN.md and may only shrink. Regenerate with
#   go test ./internal/crashtest -run TestEveryAbortPointKeepsTheInvariants -update
`
	if err := os.WriteFile(expectedFailuresFile, []byte(header+strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// stepMatches reports whether the step's "kind detail" contains want, or
// is want without its "$" when it ends in one.
func stepMatches(s Step, want string) bool {
	got := string(s.Kind) + " " + s.Detail
	if exact, ok := strings.CutSuffix(want, "$"); ok {
		return got == exact
	}
	return strings.Contains(got, want)
}
