package domain_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const (
	grabbed           = domain.DownloadJobGrabbed
	downloading       = domain.DownloadJobDownloading
	completed         = domain.DownloadJobCompleted
	importing         = domain.DownloadJobImporting
	importBlocked     = domain.DownloadJobImportBlocked
	imported          = domain.DownloadJobImported
	removalAuthorised = domain.DownloadJobRemovalAuthorised
	removed           = domain.DownloadJobRemoved
	failed            = domain.DownloadJobFailed
	ignored           = domain.DownloadJobIgnored
	gone              = domain.DownloadJobGone
)

// legalDownloadJobTransitions is section 2 of the Phase 5 design (T1–T15),
// written out per (state, event). Every pair not listed must be rejected.
var legalDownloadJobTransitions = map[domain.DownloadJobEvent]map[domain.DownloadJobState]domain.DownloadJobState{
	domain.DownloadJobListed:          {grabbed: downloading},
	domain.DownloadJobClientCompleted: {grabbed: completed, downloading: completed},
	domain.DownloadJobImportStarted:   {completed: importing, importBlocked: importing},
	domain.DownloadJobImportCommitted: {importing: imported},
	domain.DownloadJobImportFailed:    {completed: importBlocked, importing: importBlocked},
	domain.DownloadJobClientResumed:   {importBlocked: downloading},
	domain.DownloadJobAuthorise:       {imported: removalAuthorised},
	domain.DownloadJobClientRemoved:   {removalAuthorised: removed},
	domain.DownloadJobProofLost:       {removalAuthorised: imported},
	// A removal the client refused, deleting nothing, ends its authority:
	// a job no import of which committed is failed (one that imported is
	// imported again, TestARefusedRemovalLeavesAnImportedJobImported).
	domain.DownloadJobRemovalRefused: {removalAuthorised: failed},
	domain.DownloadJobClientFailed:    {grabbed: failed, downloading: failed, completed: failed, importBlocked: failed},
	domain.DownloadJobFailedCleanup:   {failed: removalAuthorised},
	domain.DownloadJobUserRemove: {
		grabbed: removalAuthorised, downloading: removalAuthorised, completed: removalAuthorised, importing: removalAuthorised,
		importBlocked: removalAuthorised, imported: removalAuthorised, failed: removalAuthorised,
		removalAuthorised: removalAuthorised,
	},
	domain.DownloadJobIgnore: {
		grabbed: ignored, downloading: ignored, completed: ignored, importing: ignored,
		importBlocked: ignored, imported: ignored, failed: ignored, removalAuthorised: ignored,
	},
	domain.DownloadJobVanish: {
		grabbed: gone, downloading: gone, completed: gone, importing: gone,
		importBlocked: gone, imported: gone, failed: gone, removalAuthorised: removed,
	},
}

// removalOnEntry is who authorises the removal each event that enters
// removal_authorised stands for.
var removalOnEntry = map[domain.DownloadJobEvent]domain.DownloadJobRemoval{
	domain.DownloadJobAuthorise:     domain.DownloadJobRemovalImport,
	domain.DownloadJobFailedCleanup: domain.DownloadJobRemovalFailed,
	domain.DownloadJobUserRemove:    domain.DownloadJobRemovalUser,
}

const gen = "2026-12-10T11:00:00Z"

// facts is a job in state whose generation is bound, with the removal
// authority that state implies (the proof's, for the removal states).
func facts(state domain.DownloadJobState) domain.DownloadJobFacts {
	f := domain.DownloadJobFacts{State: state, Generation: gen}
	if state == removalAuthorised || state == removed {
		f.Removal = domain.DownloadJobRemovalImport
	}
	return f
}

func TestEveryDownloadJobStateEventPairIsLegalOnlyWhereTheDesignSaysSo(t *testing.T) {
	states, events := domain.AllDownloadJobStates(), domain.AllDownloadJobEvents()
	if len(states) != 11 || len(events) != 15 {
		t.Fatalf("%d states and %d events, want 11 and 15", len(states), len(events))
	}
	for ev := range legalDownloadJobTransitions {
		if !containsEvent(events, ev) {
			t.Fatalf("the table names event %q that the machine does not have", ev)
		}
	}
	legal := 0
	for _, from := range states {
		for _, ev := range events {
			t.Run(fmt.Sprintf("%s/%s", from, ev), func(t *testing.T) {
				next, err := facts(from).Next(ev, gen)
				want, ok := legalDownloadJobTransitions[ev][from]
				if !ok {
					if !errors.Is(err, domain.ErrInvalidStateTransition) {
						t.Fatalf("%s on %s = %+v, %v; want ErrInvalidStateTransition", ev, from, next, err)
					}
					return
				}
				legal++
				if err != nil {
					t.Fatalf("%s on %s: %v, want %s", ev, from, err, want)
				}
				if next.State != want || next.Generation != gen {
					t.Fatalf("%s on %s = %+v, want state %s with generation kept", ev, from, next, want)
				}
				wantRemoval := domain.DownloadJobRemoval("")
				switch want {
				case removalAuthorised:
					wantRemoval = removalOnEntry[ev]
				case removed:
					wantRemoval = facts(from).Removal
				}
				if next.Removal != wantRemoval {
					t.Fatalf("%s on %s: removal %q, want %q", ev, from, next.Removal, wantRemoval)
				}
			})
		}
	}
	if legal != 42 {
		t.Fatalf("%d legal pairs, want the design's 42", legal)
	}
}

func containsEvent(events []domain.DownloadJobEvent, ev domain.DownloadJobEvent) bool {
	for _, e := range events {
		if e == ev {
			return true
		}
	}
	return false
}

// I3 and I6: removal on the proof's authority is entered only from imported,
// only for a bound generation, and only for the generation the client
// reports now.
func TestRemovalOnTheImportsAuthorityNeedsTheCurrentKnownGeneration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		job      domain.DownloadJobFacts
		observed string
		want     error
	}{
		{"unknown generation", domain.DownloadJobFacts{State: imported}, "", domain.ErrInvalidStateTransition},
		{"unknown generation, client reports one", domain.DownloadJobFacts{State: imported}, gen, domain.ErrInvalidStateTransition},
		{"client reports another generation", facts(imported), "2026-12-10T13:00:00Z", domain.ErrGenerationChanged},
		{"client reports none", facts(imported), "", domain.ErrGenerationChanged},
		{"failed cleanup of an unknown generation", domain.DownloadJobFacts{State: failed}, "", domain.ErrInvalidStateTransition},
		{"failed cleanup of another generation", facts(failed), "2026-12-10T13:00:00Z", domain.ErrGenerationChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := domain.DownloadJobAuthorise
			if tc.job.State == failed {
				ev = domain.DownloadJobFailedCleanup
			}
			if next, err := tc.job.Next(ev, tc.observed); !errors.Is(err, tc.want) {
				t.Fatalf("%s = %+v, %v; want %v", ev, next, err, tc.want)
			}
		})
	}
	// The user may remove a download whose generation is unknown.
	next, err := domain.DownloadJobFacts{State: imported}.Next(domain.DownloadJobUserRemove, "")
	if err != nil || next.State != removalAuthorised || next.Removal != domain.DownloadJobRemovalUser {
		t.Fatalf("user removal of an unknown generation = %+v, %v", next, err)
	}
	// Only the proof's authorisation can be lost: a user's or a failed
	// download's removal is retried, not taken back.
	for _, r := range []domain.DownloadJobRemoval{domain.DownloadJobRemovalUser, domain.DownloadJobRemovalFailed} {
		job := domain.DownloadJobFacts{State: removalAuthorised, Generation: gen, Removal: r}
		if _, err := job.Next(domain.DownloadJobProofLost, gen); !errors.Is(err, domain.ErrInvalidStateTransition) {
			t.Errorf("proof lost on a %s removal: %v, want ErrInvalidStateTransition", r, err)
		}
	}
}

// A removal goes ahead only for the generation it was authorised for.
func TestARemovalIsRecordedOnlyForTheAuthorisedGeneration(t *testing.T) {
	if _, err := facts(removalAuthorised).Next(domain.DownloadJobClientRemoved, "2026-12-10T13:00:00Z"); !errors.Is(err, domain.ErrGenerationChanged) {
		t.Fatalf("removal of another generation: %v, want ErrGenerationChanged", err)
	}
	user := domain.DownloadJobFacts{State: removalAuthorised, Removal: domain.DownloadJobRemovalUser}
	if next, err := user.Next(domain.DownloadJobClientRemoved, ""); err != nil || next.State != removed || next.Removal != domain.DownloadJobRemovalUser {
		t.Fatalf("user removal of an unknown generation = %+v, %v", next, err)
	}
}

// The generation is bound once, while the client lists or completes the
// item before it is imported, and never changed.
func TestTheGenerationIsBoundOnceBeforeImport(t *testing.T) {
	for _, ev := range []domain.DownloadJobEvent{domain.DownloadJobListed, domain.DownloadJobClientCompleted} {
		next, err := domain.DownloadJobFacts{State: grabbed}.Next(ev, gen)
		if err != nil || next.Generation != gen {
			t.Errorf("%s binds = %+v, %v; want generation %s", ev, next, err, gen)
		}
		if _, err := facts(grabbed).Next(ev, "2026-12-10T13:00:00Z"); !errors.Is(err, domain.ErrGenerationChanged) {
			t.Errorf("%s rebinding: %v, want ErrGenerationChanged", ev, err)
		}
		// A client that reports no generation (a queued Usenet job) keeps
		// the job unbound.
		if next, err := (domain.DownloadJobFacts{State: grabbed}).Next(ev, ""); err != nil || next.Generation != "" {
			t.Errorf("%s with none observed = %+v, %v", ev, next, err)
		}
	}
	// Other events never bind, and refuse an item of another generation.
	next, err := domain.DownloadJobFacts{State: completed}.Next(domain.DownloadJobImportStarted, gen)
	if err != nil || next.Generation != "" {
		t.Errorf("import start bound a generation: %+v, %v", next, err)
	}
	for _, ev := range []domain.DownloadJobEvent{domain.DownloadJobImportStarted, domain.DownloadJobClientFailed, domain.DownloadJobUserRemove} {
		if _, err := facts(completed).Next(ev, "2026-12-10T13:00:00Z"); !errors.Is(err, domain.ErrGenerationChanged) {
			t.Errorf("%s for another generation: %v, want ErrGenerationChanged", ev, err)
		}
	}
	// Vanishing and ignoring are about the job, whatever the client lists.
	for _, ev := range []domain.DownloadJobEvent{domain.DownloadJobVanish, domain.DownloadJobIgnore} {
		if _, err := facts(imported).Next(ev, "2026-12-10T13:00:00Z"); err != nil {
			t.Errorf("%s with another generation listed: %v", ev, err)
		}
	}
}

func TestADownloadJobStartsOnlyWhereItsOriginCanSeeIt(t *testing.T) {
	for _, tc := range []struct {
		origin     domain.DownloadJobOrigin
		state      domain.DownloadJobState
		generation string
		ok         bool
	}{
		{domain.DownloadJobOriginGrab, grabbed, "", true},
		{domain.DownloadJobOriginGrab, grabbed, gen, false},
		{domain.DownloadJobOriginGrab, downloading, "", false},
		{domain.DownloadJobOriginExternal, downloading, gen, true},
		{domain.DownloadJobOriginExternal, downloading, "", true},
		{domain.DownloadJobOriginExternal, completed, gen, true},
		{domain.DownloadJobOriginExternal, failed, gen, true},
		{domain.DownloadJobOriginExternal, grabbed, "", false},
		{domain.DownloadJobOriginExternal, imported, gen, false},
		{domain.DownloadJobOriginManual, completed, "", true},
		{domain.DownloadJobOriginManual, completed, gen, false},
		{domain.DownloadJobOriginManual, downloading, "", false},
		{"other", completed, "", false},
	} {
		err := domain.ValidDownloadJobStart(tc.origin, tc.state, tc.generation)
		if (err == nil) != tc.ok {
			t.Errorf("start %s in %s with generation %q: %v, want ok=%v", tc.origin, tc.state, tc.generation, err, tc.ok)
		}
		if err != nil && !errors.Is(err, domain.ErrInvalidStateTransition) {
			t.Errorf("start %s in %s: %v, want ErrInvalidStateTransition", tc.origin, tc.state, err)
		}
	}
}

// The queue shows jobs in the wire states of TrackedDownloadState, which
// do not change; removed and gone jobs are not shown.
func TestDownloadJobStatesMapOntoTheUnchangedWireStates(t *testing.T) {
	want := map[domain.DownloadJobState]domain.TrackedDownloadState{
		grabbed:           domain.TrackedDownloadStateQueued,
		downloading:       domain.TrackedDownloadStateDownloading,
		completed:         domain.TrackedDownloadStateImportPending,
		importing:         domain.TrackedDownloadStateImporting,
		importBlocked:     domain.TrackedDownloadStateImportBlocked,
		imported:          domain.TrackedDownloadStateImported,
		removalAuthorised: domain.TrackedDownloadStateImported,
		failed:            domain.TrackedDownloadStateFailed,
	}
	for _, s := range domain.AllDownloadJobStates() {
		wire, shown := s.Wire()
		w, ok := want[s]
		if shown != ok || wire != w {
			t.Errorf("%s = %q shown=%v, want %q shown=%v", s, wire, shown, w, ok)
		}
		if s.Terminal() != (s == removed || s == ignored || s == gone) {
			t.Errorf("%s terminal = %v", s, s.Terminal())
		}
	}
}

// A grab that fails before any poll saw it downloading binds the generation
// the client reports for the failed item, so its failed cleanup can pass.
// A failure on the import path binds nothing: such a job's generation was
// bound when the client completed the item, or is unknown for good.
func TestAFailureBeforeImportBindsTheReportedGeneration(t *testing.T) {
	for _, from := range []domain.DownloadJobState{grabbed, downloading} {
		next, err := domain.DownloadJobFacts{State: from}.Next(domain.DownloadJobClientFailed, gen)
		if err != nil || next.State != failed || next.Generation != gen {
			t.Fatalf("client_failed from unbound %s = %+v, %v; want failed bound to %s", from, next, err, gen)
		}
		cleaned, err := next.Next(domain.DownloadJobFailedCleanup, gen)
		if err != nil || cleaned.Removal != domain.DownloadJobRemovalFailed {
			t.Fatalf("failed cleanup after a failure from %s = %+v, %v", from, cleaned, err)
		}
		if next, err := (domain.DownloadJobFacts{State: from}).Next(domain.DownloadJobClientFailed, ""); err != nil || next.Generation != "" {
			t.Fatalf("client_failed from unbound %s with none reported = %+v, %v; want unbound", from, next, err)
		}
	}
	for _, from := range []domain.DownloadJobState{completed, importBlocked} {
		next, err := domain.DownloadJobFacts{State: from}.Next(domain.DownloadJobClientFailed, gen)
		if err != nil || next.State != failed || next.Generation != "" {
			t.Fatalf("client_failed from unbound %s = %+v, %v; want failed, still unbound", from, next, err)
		}
	}
}

// A removal is recorded for a bound job only when the client reported
// exactly the bound generation for the item it removed; a report of none is
// not a match. A job of unknown generation the user asked to remove accepts
// one. The item going is vanish, not a removal.
func TestARecordedRemovalOfABoundJobNeedsItsGeneration(t *testing.T) {
	for _, r := range []domain.DownloadJobRemoval{domain.DownloadJobRemovalImport, domain.DownloadJobRemovalUser, domain.DownloadJobRemovalFailed} {
		bound := domain.DownloadJobFacts{State: removalAuthorised, Generation: gen, Removal: r}
		if next, err := bound.Next(domain.DownloadJobClientRemoved, ""); !errors.Is(err, domain.ErrGenerationChanged) {
			t.Errorf("%s removal of a bound job with none reported = %+v, %v; want ErrGenerationChanged", r, next, err)
		}
		if next, err := bound.Next(domain.DownloadJobClientRemoved, gen); err != nil || next.State != removed {
			t.Errorf("%s removal of a bound job with its generation = %+v, %v", r, next, err)
		}
		if next, err := bound.Next(domain.DownloadJobVanish, ""); err != nil || next.State != removed {
			t.Errorf("%s authorised job vanishing = %+v, %v; want removed", r, next, err)
		}
	}
	unbound := domain.DownloadJobFacts{State: removalAuthorised, Removal: domain.DownloadJobRemovalUser}
	if next, err := unbound.Next(domain.DownloadJobClientRemoved, ""); err != nil || next.State != removed {
		t.Fatalf("user removal of an unbound job with none reported = %+v, %v", next, err)
	}
}

// A job blocked without a generation finished downloading without one: a
// client that reports none, or an import recorded before generations were.
// The client resuming it does not reopen it, or the next completion would
// bind whatever the client lists then and make it removable (I6).
func TestAJobBlockedWithoutAGenerationDoesNotResume(t *testing.T) {
	if _, err := (domain.DownloadJobFacts{State: importBlocked}).Next(domain.DownloadJobClientResumed, gen); !errors.Is(err, domain.ErrInvalidStateTransition) {
		t.Fatalf("an unbound blocked job resumed: %v, want ErrInvalidStateTransition", err)
	}
	if next, err := facts(importBlocked).Next(domain.DownloadJobClientResumed, gen); err != nil || next.State != downloading {
		t.Fatalf("a bound blocked job on resume = %+v, %v; want downloading", next, err)
	}
}

// The user's removal is for the item the user saw: it binds the generation
// the client reports for it. One the client named none for is never
// replayed: it can only be dropped, to ignored.
func TestAUserRemovalIsBoundToTheItemTheUserSaw(t *testing.T) {
	next, err := domain.DownloadJobFacts{State: downloading}.Next(domain.DownloadJobUserRemove, gen)
	if err != nil || next.Generation != gen || next.Removal != domain.DownloadJobRemovalUser {
		t.Fatalf("user removal of an unbound job = %+v, %v; want it bound to %s", next, err, gen)
	}
	unknown := domain.DownloadJobFacts{State: removalAuthorised, Removal: domain.DownloadJobRemovalUser}
	if next, err := unknown.Next(domain.DownloadJobIgnore, ""); err != nil || next.State != ignored || next.Removal != "" {
		t.Fatalf("dropping a user removal of unknown generation = %+v, %v; want ignored", next, err)
	}
	// The user may dismiss any authorised removal that is stuck, and the
	// client may refuse one as read-only: it is dropped, and the item
	// stays in its client.
	bound := domain.DownloadJobFacts{State: removalAuthorised, Generation: gen, Removal: domain.DownloadJobRemovalUser}
	if next, err := bound.Next(domain.DownloadJobIgnore, ""); err != nil || next.State != ignored || next.Removal != "" || next.Generation != gen {
		t.Fatalf("dropping a user removal of a known generation = %+v, %v; want ignored", next, err)
	}
	for _, j := range []domain.DownloadJobFacts{
		{State: removalAuthorised, Removal: domain.DownloadJobRemovalFailed},
		facts(removalAuthorised),
	} {
		if next, err := j.Next(domain.DownloadJobIgnore, ""); err != nil || next.State != ignored || next.Removal != "" {
			t.Errorf("ignore on %+v = %+v, %v; want ignored with the removal dropped", j, next, err)
		}
	}
}

// An authorised removal is shown by its authority: an import's as
// imported, a failed download's or a user's as failed.
func TestAnAuthorisedRemovalIsShownByItsAuthority(t *testing.T) {
	for removal, want := range map[domain.DownloadJobRemoval]domain.TrackedDownloadState{
		domain.DownloadJobRemovalImport: domain.TrackedDownloadStateImported,
		domain.DownloadJobRemovalFailed: domain.TrackedDownloadStateFailed,
		domain.DownloadJobRemovalUser:   domain.TrackedDownloadStateFailed,
	} {
		wire, shown := domain.DownloadJobFacts{State: removalAuthorised, Removal: removal}.Wire()
		if wire != want || shown != (want != "") {
			t.Errorf("removal by %s = %q shown=%v, want %q", removal, wire, shown, want)
		}
	}
	if _, shown := (domain.DownloadJobFacts{State: ignored}).Wire(); shown {
		t.Error("an ignored job is shown")
	}
}

// A user's removal takes over a removal authorised on the import's or a
// failed download's authority, for the item that removal was authorised
// for; one the user already authorised is not asked for again.
func TestAUserRemovalTakesOverAnotherAuthorisedRemoval(t *testing.T) {
	for _, removal := range []domain.DownloadJobRemoval{domain.DownloadJobRemovalImport, domain.DownloadJobRemovalFailed} {
		job := domain.DownloadJobFacts{State: removalAuthorised, Generation: gen, Removal: removal}
		next, err := job.Next(domain.DownloadJobUserRemove, gen)
		if err != nil || next.State != removalAuthorised || next.Removal != domain.DownloadJobRemovalUser || next.Generation != gen {
			t.Errorf("user removal of a %q removal = %+v, %v; want the user's", removal, next, err)
		}
		if _, err := job.Next(domain.DownloadJobUserRemove, "2026-12-10T13:00:00Z"); !errors.Is(err, domain.ErrGenerationChanged) {
			t.Errorf("user removal of a %q removal for another generation: %v, want ErrGenerationChanged", removal, err)
		}
	}
	users := domain.DownloadJobFacts{State: removalAuthorised, Generation: gen, Removal: domain.DownloadJobRemovalUser}
	if _, err := users.Next(domain.DownloadJobUserRemove, gen); !errors.Is(err, domain.ErrInvalidStateTransition) {
		t.Errorf("user removal of the user's removal: %v, want ErrInvalidStateTransition", err)
	}
}

// A user's removal of a download that imported is shown as imported, not
// failed: the user removed it from the client, and its import stands.
func TestAUserRemovalOfAnImportedDownloadIsShownAsImported(t *testing.T) {
	for imported, want := range map[bool]domain.TrackedDownloadState{
		true:  domain.TrackedDownloadStateImported,
		false: domain.TrackedDownloadStateFailed,
	} {
		wire, shown := domain.DownloadJobFacts{State: removalAuthorised, Removal: domain.DownloadJobRemovalUser, Imported: imported}.Wire()
		if wire != want || !shown {
			t.Errorf("user removal, imported=%v = %q shown=%v, want %q", imported, wire, shown, want)
		}
	}
}

// The import fact survives the transitions after a committed import, so a
// user's removal reached through Next is shown as imported.
func TestAUserRemovalReachedThroughNextAfterAnImportIsShownAsImported(t *testing.T) {
	job, err := domain.DownloadJobFacts{State: importing, Generation: "g1"}.Next(domain.DownloadJobImportCommitted, "g1")
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range []domain.DownloadJobEvent{domain.DownloadJobAuthorise, domain.DownloadJobUserRemove} {
		if job, err = job.Next(ev, "g1"); err != nil {
			t.Fatalf("%s: %v", ev, err)
		}
	}
	if wire, shown := job.Wire(); wire != domain.TrackedDownloadStateImported || !shown {
		t.Fatalf("user removal after a committed import = %q shown=%v, want imported", wire, shown)
	}
	direct, err := domain.DownloadJobFacts{State: imported, Generation: "g1", Imported: true}.Next(domain.DownloadJobUserRemove, "g1")
	if err != nil {
		t.Fatal(err)
	}
	if wire, _ := direct.Wire(); wire != domain.TrackedDownloadStateImported {
		t.Fatalf("user removal of an imported job = %q, want imported", wire)
	}
}

// A refused removal of a job an import of which committed leaves it
// imported, whatever authorised the removal, and drops the authority.
func TestARefusedRemovalLeavesAnImportedJobImported(t *testing.T) {
	for _, removal := range []domain.DownloadJobRemoval{domain.DownloadJobRemovalImport, domain.DownloadJobRemovalUser, domain.DownloadJobRemovalFailed} {
		job := domain.DownloadJobFacts{State: removalAuthorised, Removal: removal, Imported: true}
		next, err := job.Next(domain.DownloadJobRemovalRefused, "")
		if err != nil || next.State != imported || next.Removal != "" || !next.Imported {
			t.Errorf("%s removal refused = %+v, %v; want imported with no removal", removal, next, err)
		}
	}
}
