package crashtest

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const expectedFailuresFile = "expected_failures.txt"

var update = flag.Bool("update", false, "rewrite "+expectedFailuresFile+" from this run")

// failure is one line of the expected-failures list: a scenario, the class of
// abort point it stopped at, and the invariant found violated afterwards.
type failure struct {
	scenario, class, invariant string
}

func (f failure) String() string { return f.scenario + " " + f.class + " " + f.invariant }

// TestEveryAbortPointKeepsTheInvariants stops each scenario at every abort
// point it reaches, restarts, and checks the invariants. Violations on today's
// code are listed in expected_failures.txt. The test fails when a scenario
// violates an invariant not on the list, and when a listed violation no
// longer happens, so the list can only shrink.
func TestEveryAbortPointKeepsTheInvariants(t *testing.T) {
	observed := make(map[failure]string)
	ran := make(map[string]bool)
	for _, sc := range scenarios() {
		t.Run(sc.Name, func(t *testing.T) {
			if sc.Skip != "" {
				t.Skip(sc.Skip)
			}
			if testing.Short() && !sc.Short {
				t.Skip("runs without -short")
			}
			ran[sc.Name] = true
			for _, o := range enumerate(t, sc) {
				where := "completed run"
				if o.Step != nil {
					where = fmt.Sprintf("abort point %d (%s %s)", o.AbortAt, o.Step.Kind, o.Step.Detail)
				}
				for _, v := range o.Violations {
					t.Logf("%s: %s", where, v)
					f := failure{sc.Name, o.Class(), string(v.Invariant)}
					if _, seen := observed[f]; !seen {
						observed[f] = fmt.Sprintf("%s: %s", where, v)
					}
				}
			}
		})
	}

	expected := readExpectedFailures(t)
	if *update {
		keep := slices.Collect(maps.Keys(observed))
		for f := range expected {
			if !ran[f.scenario] {
				keep = append(keep, f)
			}
		}
		writeExpectedFailures(t, keep)
		return
	}
	var unexpected, fixed []string
	for f, example := range observed {
		if !expected[f] {
			unexpected = append(unexpected, f.String()+"\n    e.g. "+example)
		}
	}
	for f := range expected {
		if ran[f.scenario] {
			if _, still := observed[f]; !still {
				fixed = append(fixed, f.String())
			}
		}
	}
	slices.Sort(unexpected)
	slices.Sort(fixed)
	if len(unexpected) > 0 {
		t.Errorf("invariant violations not in %s:\n%s", expectedFailuresFile, strings.Join(unexpected, "\n"))
	}
	if len(fixed) > 0 {
		t.Errorf("listed in %s but no longer happening; delete these lines:\n%s", expectedFailuresFile, strings.Join(fixed, "\n"))
	}
}

// enumerate runs sc once to count its abort points, then once per abort point.
func enumerate(t *testing.T, sc Scenario) []Outcome {
	t.Helper()
	ctx := context.Background()
	dry, steps, err := Run(ctx, t.TempDir(), sc, 0)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if dry.RunErr != nil {
		t.Fatalf("scenario fails without a crash: %v", dry.RunErr)
	}
	if len(steps) == 0 {
		t.Fatal("scenario reached no abort point")
	}
	for i, s := range steps {
		t.Logf("abort point %d: %s %s", i+1, s.Kind, s.Detail)
	}
	outcomes := []Outcome{dry}
	var mu sync.Mutex
	t.Run("abort", func(t *testing.T) {
		for k := 1; k <= len(steps); k++ {
			t.Run(strconv.Itoa(k), func(t *testing.T) {
				t.Parallel()
				o, _, err := Run(ctx, t.TempDir(), sc, k)
				if err != nil {
					t.Fatal(err)
				}
				mu.Lock()
				outcomes = append(outcomes, o)
				mu.Unlock()
			})
		}
	})
	return outcomes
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
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			t.Fatalf("%s: malformed line %q", expectedFailuresFile, line)
		}
		out[failure{fields[0], fields[1], fields[2]}] = true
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
	header := `# Invariant violations the crash harness finds on today's code: one line per
# scenario, class of abort point and violated invariant. This is the backlog for
# Phases 3–5 of STABILITY_PLAN.md and may only shrink. Regenerate with
#   go test ./internal/crashtest -run TestEveryAbortPointKeepsTheInvariants -update
`
	if err := os.WriteFile(expectedFailuresFile, []byte(header+strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
