package domain

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

var (
	// ErrInvalidStateTransition is returned when a state machine rejects an illegal transition.
	ErrInvalidStateTransition = errors.New("invalid state transition")
)

// TrackedDownloadState encodes the single authoritative lifecycle state of a tracked download.
type TrackedDownloadState string

const (
	TrackedDownloadStateQueued        TrackedDownloadState = "queued"
	TrackedDownloadStateDownloading   TrackedDownloadState = "downloading"
	TrackedDownloadStateImportPending TrackedDownloadState = "import_pending"
	TrackedDownloadStateImporting     TrackedDownloadState = "importing"
	TrackedDownloadStateImported      TrackedDownloadState = "imported"
	TrackedDownloadStateImportBlocked TrackedDownloadState = "import_blocked"
	TrackedDownloadStateFailed        TrackedDownloadState = "failed"
	TrackedDownloadStateIgnored       TrackedDownloadState = "ignored"
)

// Valid reports whether s is a recognized TrackedDownloadState.
func (s TrackedDownloadState) Valid() bool {
	switch s {
	case TrackedDownloadStateQueued,
		TrackedDownloadStateDownloading,
		TrackedDownloadStateImportPending,
		TrackedDownloadStateImporting,
		TrackedDownloadStateImported,
		TrackedDownloadStateImportBlocked,
		TrackedDownloadStateFailed,
		TrackedDownloadStateIgnored:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether no further state transitions are permitted from s.
func (s TrackedDownloadState) IsTerminal() bool {
	return s == TrackedDownloadStateImported || s == TrackedDownloadStateFailed || s == TrackedDownloadStateIgnored
}

var trackedDownloadTransitions = map[TrackedDownloadState]map[TrackedDownloadState]bool{
	TrackedDownloadStateQueued: {
		TrackedDownloadStateDownloading:   true,
		TrackedDownloadStateImportPending: true,
		TrackedDownloadStateImportBlocked: true,
		TrackedDownloadStateFailed:        true,
		TrackedDownloadStateIgnored:       true,
	},
	TrackedDownloadStateDownloading: {
		TrackedDownloadStateImportPending: true,
		TrackedDownloadStateImportBlocked: true,
		TrackedDownloadStateFailed:        true,
		TrackedDownloadStateIgnored:       true,
	},
	TrackedDownloadStateImportPending: {
		TrackedDownloadStateImporting:     true,
		TrackedDownloadStateImportBlocked: true,
		TrackedDownloadStateFailed:        true,
		TrackedDownloadStateIgnored:       true,
	},
	TrackedDownloadStateImporting: {
		TrackedDownloadStateImported:      true,
		TrackedDownloadStateImportBlocked: true,
		TrackedDownloadStateFailed:        true,
	},
	TrackedDownloadStateImportBlocked: {
		TrackedDownloadStateImportPending: true,
		TrackedDownloadStateImporting:     true,
		TrackedDownloadStateFailed:        true,
		TrackedDownloadStateIgnored:       true,
	},
	TrackedDownloadStateImported: {},
	TrackedDownloadStateFailed:   {},
	TrackedDownloadStateIgnored:  {},
}

// TrackedDownloadStatus summarizes health of a tracked download.
type TrackedDownloadStatus string

const (
	TrackedDownloadStatusOk      TrackedDownloadStatus = "ok"
	TrackedDownloadStatusWarning TrackedDownloadStatus = "warning"
	TrackedDownloadStatusError   TrackedDownloadStatus = "error"
)

// TrackedDownloadStatusMessage holds a grouped user-visible status message.
type TrackedDownloadStatusMessage struct {
	Title    string   `json:"title"`
	Messages []string `json:"messages"`
}

// TrackedDownload tracks an active download from a download client through import.
type TrackedDownload struct {
	// QueueID is the ID of the download's queue entry.
	QueueID            int64                          `json:"queueId"`
	ID                 string                         `json:"id"`
	DownloadClientID   int64                          `json:"downloadClientId"`
	Title              string                         `json:"title"`
	Protocol           Protocol                       `json:"protocol"`
	Indexer            string                         `json:"indexer,omitempty"`
	OutputPath         string                         `json:"outputPath,omitempty"`
	Size               int64                          `json:"size"`
	SizeLeft           int64                          `json:"sizeLeft"`
	TimeLeft           *time.Duration                 `json:"timeLeft,omitempty"`
	ClientStatus       string                         `json:"clientStatus,omitempty"`
	ClientStatusDetail string                         `json:"clientStatusDetail,omitempty"`
	State              TrackedDownloadState           `json:"state"`
	Status             TrackedDownloadStatus          `json:"status"`
	StatusMessages     []TrackedDownloadStatusMessage `json:"statusMessages"`
	MovieID            *int64                         `json:"movieId,omitempty"`
	Quality            *QualityModel                  `json:"quality,omitempty"`
	AddedAt            time.Time                      `json:"addedAt"`
	UpdatedAt          time.Time                      `json:"updatedAt"`
}

// NewTrackedDownload constructs a TrackedDownload in the initial queued state.
func NewTrackedDownload(id string, clientID int64, title string, protocol Protocol, now time.Time) TrackedDownload {
	return TrackedDownload{
		ID:               id,
		DownloadClientID: clientID,
		Title:            title,
		Protocol:         protocol,
		State:            TrackedDownloadStateQueued,
		Status:           TrackedDownloadStatusOk,
		StatusMessages:   []TrackedDownloadStatusMessage{},
		AddedAt:          now.UTC(),
		UpdatedAt:        now.UTC(),
	}
}

// Transition validates and applies a TrackedDownloadState transition.
func (td *TrackedDownload) Transition(next TrackedDownloadState) error {
	if !next.Valid() {
		return fmt.Errorf("%w: unknown tracked download state %q", ErrInvalidStateTransition, next)
	}
	allowed, ok := trackedDownloadTransitions[td.State]
	if !ok || !allowed[next] {
		return fmt.Errorf("%w: tracked download %q -> %q", ErrInvalidStateTransition, td.State, next)
	}
	td.State = next
	switch next {
	case TrackedDownloadStateFailed:
		td.Status = TrackedDownloadStatusError
	case TrackedDownloadStateImportBlocked:
		if td.Status == TrackedDownloadStatusOk {
			td.Status = TrackedDownloadStatusWarning
		}
	case TrackedDownloadStateImported:
		td.Status = TrackedDownloadStatusOk
		td.StatusMessages = []TrackedDownloadStatusMessage{}
	}
	return nil
}

// Warn sets warning status and attaches status messages.
func (td *TrackedDownload) Warn(title string, messages ...string) {
	td.Status = TrackedDownloadStatusWarning
	td.StatusMessages = append(td.StatusMessages, TrackedDownloadStatusMessage{
		Title:    title,
		Messages: append([]string(nil), messages...),
	})
}

// SetError sets error status and attaches status messages.
func (td *TrackedDownload) SetError(title string, messages ...string) {
	td.Status = TrackedDownloadStatusError
	td.StatusMessages = append(td.StatusMessages, TrackedDownloadStatusMessage{
		Title:    title,
		Messages: append([]string(nil), messages...),
	})
}

// CommandStatus represents the lifecycle state of an async command in SQLite.
type CommandStatus string

const (
	CommandStatusQueued    CommandStatus = "queued"
	CommandStatusStarted   CommandStatus = "started"
	CommandStatusCompleted CommandStatus = "completed"
	CommandStatusFailed    CommandStatus = "failed"
	CommandStatusAborted   CommandStatus = "aborted"
)

// Valid reports whether s is a recognized CommandStatus.
func (s CommandStatus) Valid() bool {
	switch s {
	case CommandStatusQueued, CommandStatusStarted, CommandStatusCompleted, CommandStatusFailed, CommandStatusAborted:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether the command has reached a final state.
func (s CommandStatus) IsTerminal() bool {
	return s == CommandStatusCompleted || s == CommandStatusFailed || s == CommandStatusAborted
}

// CommandTrigger identifies who initiated a command.
type CommandTrigger string

const (
	CommandTriggerUnspecified CommandTrigger = "unspecified"
	CommandTriggerManual      CommandTrigger = "manual"
	CommandTriggerScheduled   CommandTrigger = "scheduled"
)

var commandTransitions = map[CommandStatus]map[CommandStatus]bool{
	CommandStatusQueued: {
		CommandStatusStarted: true,
		CommandStatusFailed:  true,
		CommandStatusAborted: true,
	},
	CommandStatusStarted: {
		CommandStatusCompleted: true,
		CommandStatusFailed:    true,
		CommandStatusAborted:   true,
	},
	CommandStatusCompleted: {},
	CommandStatusFailed:    {},
	CommandStatusAborted:   {},
}

// Command models an asynchronous background task persisted in the command queue.
type Command struct {
	ID               int64          `json:"id"`
	Name             string         `json:"name"`
	BodyJSON         string         `json:"bodyJson"`
	Priority         int            `json:"priority"`
	Status           CommandStatus  `json:"status"`
	Trigger          CommandTrigger `json:"trigger"`
	DeduplicationKey string         `json:"deduplicationKey"`
	Message          string         `json:"message,omitempty"`
	Exception        string         `json:"exception,omitempty"`
	QueuedAt         time.Time      `json:"queuedAt"`
	StartedAt        *time.Time     `json:"startedAt,omitempty"`
	EndedAt          *time.Time     `json:"endedAt,omitempty"`
}

// NewCommand creates a Command in the initial queued state.
func NewCommand(name, bodyJSON, dedupKey string, trigger CommandTrigger, priority int, now time.Time) Command {
	if trigger == "" {
		trigger = CommandTriggerManual
	}
	if bodyJSON == "" {
		bodyJSON = "{}"
	}
	return Command{
		Name:             name,
		BodyJSON:         bodyJSON,
		Priority:         priority,
		Status:           CommandStatusQueued,
		Trigger:          trigger,
		DeduplicationKey: dedupKey,
		QueuedAt:         now.UTC(),
	}
}

func (c *Command) transition(next CommandStatus) error {
	allowed, ok := commandTransitions[c.Status]
	if !ok || !allowed[next] {
		return fmt.Errorf("%w: command %q -> %q", ErrInvalidStateTransition, c.Status, next)
	}
	c.Status = next
	return nil
}

// Start moves a queued command into started state.
func (c *Command) Start(now time.Time) error {
	if err := c.transition(CommandStatusStarted); err != nil {
		return err
	}
	ts := now.UTC()
	c.StartedAt = &ts
	return nil
}

// Complete moves a started command into completed state.
func (c *Command) Complete(now time.Time, message string) error {
	if err := c.transition(CommandStatusCompleted); err != nil {
		return err
	}
	ts := now.UTC()
	c.EndedAt = &ts
	c.Message = message
	return nil
}

// Fail moves a queued or started command into failed state.
func (c *Command) Fail(now time.Time, errMsg string) error {
	if err := c.transition(CommandStatusFailed); err != nil {
		return err
	}
	ts := now.UTC()
	c.EndedAt = &ts
	c.Exception = errMsg
	return nil
}

// Abort moves a queued or started command into aborted state.
func (c *Command) Abort(now time.Time, reason string) error {
	if err := c.transition(CommandStatusAborted); err != nil {
		return err
	}
	ts := now.UTC()
	c.EndedAt = &ts
	c.Message = reason
	return nil
}

// DownloadJobState is the lifecycle state of one client item behind a
// download ID: the row in download_jobs. TrackedDownloadState is derived
// from it for the API.
type DownloadJobState string

const (
	DownloadJobGrabbed           DownloadJobState = "grabbed"
	DownloadJobDownloading       DownloadJobState = "downloading"
	DownloadJobCompleted         DownloadJobState = "completed"
	DownloadJobImporting         DownloadJobState = "importing"
	DownloadJobImportBlocked     DownloadJobState = "import_blocked"
	DownloadJobImported          DownloadJobState = "imported"
	DownloadJobRemovalAuthorised DownloadJobState = "removal_authorised"
	DownloadJobRemoved           DownloadJobState = "removed"
	DownloadJobFailed            DownloadJobState = "failed"
	DownloadJobIgnored           DownloadJobState = "ignored"
	// DownloadJobGone is a job whose item the client no longer lists.
	DownloadJobGone DownloadJobState = "gone"
)

// AllDownloadJobStates lists every DownloadJobState.
func AllDownloadJobStates() []DownloadJobState {
	return []DownloadJobState{
		DownloadJobGrabbed, DownloadJobDownloading, DownloadJobCompleted, DownloadJobImporting,
		DownloadJobImportBlocked, DownloadJobImported, DownloadJobRemovalAuthorised, DownloadJobRemoved,
		DownloadJobFailed, DownloadJobIgnored, DownloadJobGone,
	}
}

// Terminal reports whether no event moves a job out of s.
func (s DownloadJobState) Terminal() bool {
	return s == DownloadJobRemoved || s == DownloadJobIgnored || s == DownloadJobGone
}

// Wire is the TrackedDownloadState the queue shows for s, and whether the
// queue shows a job in s at all.
func (s DownloadJobState) Wire() (TrackedDownloadState, bool) {
	switch s {
	case DownloadJobGrabbed:
		return TrackedDownloadStateQueued, true
	case DownloadJobDownloading:
		return TrackedDownloadStateDownloading, true
	case DownloadJobCompleted:
		return TrackedDownloadStateImportPending, true
	case DownloadJobImporting:
		return TrackedDownloadStateImporting, true
	case DownloadJobImportBlocked:
		return TrackedDownloadStateImportBlocked, true
	case DownloadJobImported, DownloadJobRemovalAuthorised:
		return TrackedDownloadStateImported, true
	case DownloadJobFailed:
		return TrackedDownloadStateFailed, true
	default:
		// Ignored, removed and gone jobs have left the queue.
		return "", false
	}
}

// Wire is the job's queue state, as State.Wire, with an authorised
// removal shown by its authority: an import's as imported, and a failed
// download's as failed. A user's removal stays only while the client has
// not removed the item, so the user can ask again or dismiss it; it shows
// as imported if an import of the job committed, else as failed.
func (j DownloadJobFacts) Wire() (TrackedDownloadState, bool) {
	if j.State != DownloadJobRemovalAuthorised {
		return j.State.Wire()
	}
	if j.Removal == DownloadJobRemovalImport || j.Removal == DownloadJobRemovalUser && j.Imported {
		return TrackedDownloadStateImported, true
	}
	return TrackedDownloadStateFailed, true
}

// DownloadJobEvent is what moves a download job from one state to another.
type DownloadJobEvent string

const (
	// DownloadJobListed: the client lists the item, queued or downloading.
	DownloadJobListed DownloadJobEvent = "listed"
	// DownloadJobClientCompleted: the client reports the item complete.
	DownloadJobClientCompleted DownloadJobEvent = "client_completed"
	// DownloadJobImportStarted: an import recorded its plan.
	DownloadJobImportStarted DownloadJobEvent = "import_started"
	// DownloadJobImportCommitted: the commit that left every planned source
	// with a committed file. It runs in that file journal commit.
	DownloadJobImportCommitted DownloadJobEvent = "import_committed"
	// DownloadJobImportFailed: an import could not start or finish.
	DownloadJobImportFailed DownloadJobEvent = "import_failed"
	// DownloadJobClientResumed: the client went back to downloading.
	DownloadJobClientResumed DownloadJobEvent = "client_resumed"
	// DownloadJobAuthorise: the import is proven for the item the client
	// reports now, and the client may remove it.
	DownloadJobAuthorise DownloadJobEvent = "authorise"
	// DownloadJobClientRemoved: the client removed the item.
	DownloadJobClientRemoved DownloadJobEvent = "client_removed"
	// DownloadJobProofLost: re-proving an authorised import failed.
	DownloadJobProofLost DownloadJobEvent = "proof_lost"
	// DownloadJobClientFailed: the client reports the download failed.
	DownloadJobClientFailed DownloadJobEvent = "client_failed"
	// DownloadJobFailedCleanup: a failed download nothing imported from may
	// be removed.
	DownloadJobFailedCleanup DownloadJobEvent = "failed_cleanup"
	// DownloadJobUserRemove: the user asked to remove the item from its client.
	DownloadJobUserRemove DownloadJobEvent = "user_remove"
	// DownloadJobIgnore: the user removed the job from the queue only.
	DownloadJobIgnore DownloadJobEvent = "ignore"
	// DownloadJobVanish: the client no longer lists the job's item.
	DownloadJobVanish DownloadJobEvent = "vanish"
	// DownloadJobRemovalRefused: the client refused an authorised removal
	// and deleted nothing (the item is not ready, or would reach the
	// library), or a user's removal of an item of unknown generation was
	// cut short and is not replayed. The item stays where it is.
	DownloadJobRemovalRefused DownloadJobEvent = "removal_refused"
)

// AllDownloadJobEvents lists every DownloadJobEvent.
func AllDownloadJobEvents() []DownloadJobEvent {
	return []DownloadJobEvent{
		DownloadJobListed, DownloadJobClientCompleted, DownloadJobImportStarted, DownloadJobImportCommitted,
		DownloadJobImportFailed, DownloadJobClientResumed, DownloadJobAuthorise, DownloadJobClientRemoved,
		DownloadJobProofLost, DownloadJobClientFailed, DownloadJobFailedCleanup, DownloadJobUserRemove,
		DownloadJobIgnore, DownloadJobVanish, DownloadJobRemovalRefused,
	}
}

// DownloadJobRemoval is who authorised removing a job's item from its client.
type DownloadJobRemoval string

const (
	// DownloadJobRemovalImport: a proven import of the current generation.
	DownloadJobRemovalImport DownloadJobRemoval = "import"
	// DownloadJobRemovalUser: the user asked.
	DownloadJobRemovalUser DownloadJobRemoval = "user"
	// DownloadJobRemovalFailed: a failed download nothing was imported from.
	DownloadJobRemovalFailed DownloadJobRemoval = "failed"
)

// DownloadJobOrigin is how a job came to exist.
type DownloadJobOrigin string

const (
	DownloadJobOriginGrab     DownloadJobOrigin = "grab"
	DownloadJobOriginExternal DownloadJobOrigin = "external"
	DownloadJobOriginManual   DownloadJobOrigin = "manual"
)

// ErrGenerationChanged is returned when an event observed an item of
// another generation than the one the job is bound to: the client reuses
// the download ID for something else.
var ErrGenerationChanged = errors.New("the client reports another generation of this download")

// DownloadJobFacts are the parts of a download job its transitions decide on.
// Generation "" is unknown.
type DownloadJobFacts struct {
	State      DownloadJobState
	Generation string
	Removal    DownloadJobRemoval
	// Imported records whether an import of the job committed. Wire uses it
	// to display a user's removal, and Next uses it to restore the job's
	// state after a refused removal; transitions carry it and set it on
	// DownloadJobImportCommitted.
	Imported bool
}

var (
	beforeImport = []DownloadJobState{
		DownloadJobGrabbed, DownloadJobDownloading, DownloadJobCompleted, DownloadJobImporting, DownloadJobImportBlocked,
	}
	// removable are the states the user may remove or ignore a job in.
	removable = append(slices.Clone(beforeImport), DownloadJobImported, DownloadJobFailed)
)

// downloadJobTransitions is the machine: for each event, the state it moves
// each state it is legal in to. Guards on the generation and the removal
// authority are in Next.
var downloadJobTransitions = map[DownloadJobEvent]map[DownloadJobState]DownloadJobState{
	DownloadJobListed:          {DownloadJobGrabbed: DownloadJobDownloading},
	DownloadJobClientCompleted: {DownloadJobGrabbed: DownloadJobCompleted, DownloadJobDownloading: DownloadJobCompleted},
	DownloadJobImportStarted:   {DownloadJobCompleted: DownloadJobImporting, DownloadJobImportBlocked: DownloadJobImporting},
	DownloadJobImportCommitted: {DownloadJobImporting: DownloadJobImported},
	DownloadJobImportFailed:    {DownloadJobCompleted: DownloadJobImportBlocked, DownloadJobImporting: DownloadJobImportBlocked},
	DownloadJobClientResumed:   {DownloadJobImportBlocked: DownloadJobDownloading},
	DownloadJobAuthorise:       {DownloadJobImported: DownloadJobRemovalAuthorised},
	DownloadJobClientRemoved:   {DownloadJobRemovalAuthorised: DownloadJobRemoved},
	DownloadJobProofLost:       {DownloadJobRemovalAuthorised: DownloadJobImported},
	DownloadJobClientFailed: {
		DownloadJobGrabbed: DownloadJobFailed, DownloadJobDownloading: DownloadJobFailed,
		DownloadJobCompleted: DownloadJobFailed, DownloadJobImportBlocked: DownloadJobFailed,
	},
	DownloadJobFailedCleanup: {DownloadJobFailed: DownloadJobRemovalAuthorised},
	DownloadJobUserRemove: func() map[DownloadJobState]DownloadJobState {
		m := allTo(removable, DownloadJobRemovalAuthorised)
		// The user's request takes over a removal authorised on another
		// authority (Next).
		m[DownloadJobRemovalAuthorised] = DownloadJobRemovalAuthorised
		return m
	}(),
	DownloadJobIgnore: func() map[DownloadJobState]DownloadJobState {
		m := allTo(removable, DownloadJobIgnored)
		// A removal that did not happen is dropped, never replayed (Next).
		m[DownloadJobRemovalAuthorised] = DownloadJobIgnored
		return m
	}(),
	// A refused removal ends its authority, and the job is what it was
	// left as: imported once an import of it committed, else failed (Next).
	DownloadJobRemovalRefused: {DownloadJobRemovalAuthorised: DownloadJobImported},
	DownloadJobVanish: func() map[DownloadJobState]DownloadJobState {
		m := allTo(removable, DownloadJobGone)
		// The item went while its removal was authorised: the removal
		// happened before a crash.
		m[DownloadJobRemovalAuthorised] = DownloadJobRemoved
		return m
	}(),
}

func allTo(from []DownloadJobState, to DownloadJobState) map[DownloadJobState]DownloadJobState {
	m := make(map[DownloadJobState]DownloadJobState, len(from))
	for _, s := range from {
		m[s] = to
	}
	return m
}

// Next applies ev to the job, as the client reported the item with the
// observed generation ("" when it reports none). It is the only definition
// of the download job lifecycle: internal/jobs persists what it returns.
//
// The generation is bound by listed, client_completed and user_remove
// while the job's is unknown, and by client_failed from grabbed or
// downloading, and never changed. An event for an item of another
// generation is ErrGenerationChanged, except vanish and ignore, which are
// about the job whatever the client lists now. Removal on the import's
// authority is legal only from imported, for a known generation the client
// reports now (I3, I6); a failed download's cleanup needs a known
// generation too.
func (j DownloadJobFacts) Next(ev DownloadJobEvent, observed string) (DownloadJobFacts, error) {
	to, ok := downloadJobTransitions[ev][j.State]
	if !ok {
		return j, fmt.Errorf("%w: download job %s on %s", ErrInvalidStateTransition, j.State, ev)
	}
	next := DownloadJobFacts{State: to, Generation: j.Generation, Removal: j.Removal, Imported: j.Imported || ev == DownloadJobImportCommitted}
	switch ev {
	case DownloadJobVanish, DownloadJobIgnore:
	default:
		if j.Generation != "" && observed != "" && observed != j.Generation {
			return j, fmt.Errorf("%w: bound to %s, the client reports %s", ErrGenerationChanged, j.Generation, observed)
		}
	}
	switch ev {
	case DownloadJobListed, DownloadJobClientCompleted:
		if j.Generation == "" {
			next.Generation = observed
		}
	case DownloadJobClientResumed:
		// A job blocked without a generation finished downloading without
		// one: its client reports none, or it is an import recorded before
		// generations were. Resuming it would let the next completion bind
		// whatever the client lists then (I6).
		if j.Generation == "" {
			return j, fmt.Errorf("%w: download job of unknown generation on %s", ErrInvalidStateTransition, ev)
		}
	case DownloadJobClientFailed:
		// A grab that failed before a poll saw it downloading has its
		// generation only now. On the import path it was bound when the
		// item completed, or is unknown for good.
		if j.Generation == "" && (j.State == DownloadJobGrabbed || j.State == DownloadJobDownloading) {
			next.Generation = observed
		}
	case DownloadJobAuthorise, DownloadJobFailedCleanup:
		if j.Generation == "" {
			return j, fmt.Errorf("%w: download job of unknown generation on %s", ErrInvalidStateTransition, ev)
		}
		if observed != j.Generation {
			return j, fmt.Errorf("%w: bound to %s, the client reports %q", ErrGenerationChanged, j.Generation, observed)
		}
		next.Removal = DownloadJobRemovalImport
		if ev == DownloadJobFailedCleanup {
			next.Removal = DownloadJobRemovalFailed
		}
	case DownloadJobClientRemoved:
		// The removal of a bound job's item is recorded only for that
		// generation; a report of none is not a match.
		if j.Generation != "" && observed != j.Generation {
			return j, fmt.Errorf("%w: bound to %s, the client removed %q", ErrGenerationChanged, j.Generation, observed)
		}
	case DownloadJobUserRemove:
		// A removal the user already authorised is not asked for again.
		if j.State == DownloadJobRemovalAuthorised && j.Removal == DownloadJobRemovalUser {
			return j, fmt.Errorf("%w: download job %s with a %q removal on %s", ErrInvalidStateTransition, j.State, j.Removal, ev)
		}
		// The removal is for the item the user's request saw: its
		// generation, when the client names one, is recorded with it.
		if j.Generation == "" {
			next.Generation = observed
		}
		next.Removal = DownloadJobRemovalUser
	case DownloadJobIgnore:
		if j.State == DownloadJobRemovalAuthorised {
			// The removal did not happen and is dropped, never replayed: a
			// user's of an item that cannot be told from a later one under
			// its ID, one the client refuses as read-only, or one the user
			// dismisses from the queue while it is stuck. The item stays in
			// its client.
			next.Removal = ""
		}
	case DownloadJobRemovalRefused:
		// Neither state imports the item again or removes it unasked: the
		// user removes it again, or dismisses it, from the queue.
		if !j.Imported {
			next.State = DownloadJobFailed
		}
		next.Removal = ""
	case DownloadJobProofLost:
		if j.Removal != DownloadJobRemovalImport {
			return j, fmt.Errorf("%w: a %s removal is not proof that can be lost", ErrInvalidStateTransition, j.Removal)
		}
		next.Removal = ""
	}
	return next, nil
}

// ValidDownloadJobStart reports whether a job of origin may start in state
// with generation. A grab starts before the client names its item; an
// external job is the client's item as first seen; a manual import of a
// client item nothing tracked has no known generation.
func ValidDownloadJobStart(origin DownloadJobOrigin, state DownloadJobState, generation string) error {
	ok := false
	switch origin {
	case DownloadJobOriginGrab:
		ok = state == DownloadJobGrabbed && generation == ""
	case DownloadJobOriginExternal:
		ok = state == DownloadJobDownloading || state == DownloadJobCompleted || state == DownloadJobFailed
	case DownloadJobOriginManual:
		ok = state == DownloadJobCompleted && generation == ""
	}
	if !ok {
		return fmt.Errorf("%w: a %q download job cannot start in %s with generation %q", ErrInvalidStateTransition, origin, state, generation)
	}
	return nil
}
