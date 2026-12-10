package scheduler

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

// ScheduleConfig configures periodic task intervals. Zero or negative intervals keep the default;
// set Disabled to true or use NewScheduler with explicit TaskSchedule entries to disable a task.
type ScheduleConfig struct {
	RssSync                   time.Duration
	RefreshMonitoredDownloads time.Duration
	RefreshMovie              time.Duration
	RefreshSeries             time.Duration
	Housekeeping              time.Duration
	SubtitleSearch            time.Duration
}

// DefaultScheduleConfig returns Radarr/Sonarr-aligned periodic task intervals.
func DefaultScheduleConfig() ScheduleConfig {
	return ScheduleConfig{
		RssSync:                   15 * time.Minute,
		RefreshMonitoredDownloads: 1 * time.Minute,
		RefreshMovie:              12 * time.Hour,
		RefreshSeries:             12 * time.Hour,
		Housekeeping:              24 * time.Hour,
		SubtitleSearch:            6 * time.Hour,
	}
}

// TaskStatus reports a scheduled periodic task's configuration and execution timestamps
// for /api/v3/system/task.
type TaskStatus struct {
	ID            int64         `json:"id"`
	Name          string        `json:"name"`
	TaskName      string        `json:"taskName"`
	Interval      time.Duration `json:"interval"`
	LastExecution *time.Time    `json:"lastExecution,omitempty"`
	LastStartTime *time.Time    `json:"lastStartTime,omitempty"`
	NextExecution time.Time     `json:"nextExecution"`
}

type scheduledTask struct {
	id            int64
	name          string
	commandName   string
	interval      time.Duration
	lastStartTime *time.Time
	lastExecution *time.Time
	nextExecution time.Time
}

// SchedulerOption configures a Scheduler.
type SchedulerOption func(*Scheduler)

// WithSchedulerClock overrides the clock used for task scheduling and status timestamps.
func WithSchedulerClock(now func() time.Time) SchedulerOption {
	return func(s *Scheduler) {
		if now != nil {
			s.nowFn = now
		}
	}
}

// Scheduler periodically enqueues background tasks onto CommandRunner.
type Scheduler struct {
	runner *CommandRunner
	nowFn  func() time.Time

	mu      sync.RWMutex
	tasks   map[string]*scheduledTask
	order   []string
	started bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewScheduler constructs a periodic Scheduler wired to runner and cfg.
func NewScheduler(runner *CommandRunner, cfg ScheduleConfig, opts ...SchedulerOption) *Scheduler {
	def := DefaultScheduleConfig()
	if cfg.RssSync <= 0 {
		cfg.RssSync = def.RssSync
	}
	if cfg.RefreshMonitoredDownloads <= 0 {
		cfg.RefreshMonitoredDownloads = def.RefreshMonitoredDownloads
	}
	if cfg.RefreshMovie <= 0 {
		cfg.RefreshMovie = def.RefreshMovie
	}
	if cfg.RefreshSeries <= 0 {
		cfg.RefreshSeries = def.RefreshSeries
	}
	if cfg.Housekeeping <= 0 {
		cfg.Housekeeping = def.Housekeeping
	}
	if cfg.SubtitleSearch <= 0 {
		cfg.SubtitleSearch = def.SubtitleSearch
	}

	s := &Scheduler{
		runner: runner,
		nowFn:  func() time.Time { return time.Now().UTC() },
		tasks:  make(map[string]*scheduledTask),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	now := s.nowFn().UTC()
	entries := []struct {
		id       int64
		name     string
		cmd      string
		interval time.Duration
	}{
		{1, "RSS Sync", CommandRssSync, cfg.RssSync},
		{2, "Check For Finished Download", CommandRefreshMonitoredDownloads, cfg.RefreshMonitoredDownloads},
		{3, "Refresh Movie", CommandRefreshMovie, cfg.RefreshMovie},
		{4, "Refresh Series", CommandRefreshSeries, cfg.RefreshSeries},
		{5, "Housekeeping", CommandHousekeeping, cfg.Housekeeping},
		{6, "Subtitle Search", CommandSubtitleSearch, cfg.SubtitleSearch},
	}

	for _, e := range entries {
		s.tasks[e.cmd] = &scheduledTask{
			id:            e.id,
			name:          e.name,
			commandName:   e.cmd,
			interval:      e.interval,
			nextExecution: now.Add(e.interval),
		}
		s.order = append(s.order, e.cmd)
	}

	return s
}

// Start launches the underlying CommandRunner and periodic task loops.
func (s *Scheduler) Start(ctx context.Context) error {
	if s.runner == nil {
		return errors.New("scheduler requires command runner")
	}

	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return nil
	}
	if err := s.runner.Start(ctx); err != nil {
		s.mu.Unlock()
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.started = true

	now := s.nowFn().UTC()
	cmds := make([]string, 0, len(s.order))
	for _, cmd := range s.order {
		t := s.tasks[cmd]
		t.nextExecution = now.Add(t.interval)
		cmds = append(cmds, cmd)
	}
	s.mu.Unlock()

	for _, cmd := range cmds {
		s.wg.Add(1)
		go s.runTaskLoop(runCtx, cmd)
	}
	return nil
}

// Stop halts all periodic task loops and waits for the CommandRunner to drain cleanly.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return
	}
	cancel := s.cancel
	s.started = false
	s.cancel = nil
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
	if s.runner != nil {
		s.runner.Stop()
	}
}

// ListTasks returns a snapshot of all periodic tasks and their schedules.
func (s *Scheduler) ListTasks() []TaskStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]TaskStatus, 0, len(s.order))
	for _, cmd := range s.order {
		t := s.tasks[cmd]
		var lastStart, lastExec *time.Time
		if t.lastStartTime != nil {
			v := *t.lastStartTime
			lastStart = &v
		}
		if t.lastExecution != nil {
			v := *t.lastExecution
			lastExec = &v
		}
		out = append(out, TaskStatus{
			ID:            t.id,
			Name:          t.name,
			TaskName:      t.commandName,
			Interval:      t.interval,
			LastExecution: lastExec,
			LastStartTime: lastStart,
			NextExecution: t.nextExecution,
		})
	}
	slices.SortFunc(out, func(a, b TaskStatus) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func (s *Scheduler) runTaskLoop(ctx context.Context, commandName string) {
	defer s.wg.Done()

	s.mu.RLock()
	task := s.tasks[commandName]
	interval := task.interval
	s.mu.RUnlock()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.triggerTask(ctx, commandName)
		}
	}
}

func (s *Scheduler) triggerTask(ctx context.Context, commandName string) {
	start := s.nowFn().UTC()
	_, err := s.runner.Enqueue(ctx, EnqueueCommandRequest{
		Name:    commandName,
		Trigger: domain.CommandTriggerScheduled,
	})
	end := s.nowFn().UTC()

	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.tasks[commandName]; ok {
		if err == nil {
			t.lastStartTime = &start
			t.lastExecution = &end
		}
		t.nextExecution = end.Add(t.interval)
	}
}
