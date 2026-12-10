package domain

import (
	"errors"
	"fmt"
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
