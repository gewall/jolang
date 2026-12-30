package maintenance

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Schedule says how often each job runs; zero disables a job.
type Schedule struct {
	GC       time.Duration // queue-based collection
	Sweep    time.Duration // collection with a full walk for orphans
	Scrub    time.Duration
	Snapshot time.Duration
}

// Jobs that Trigger accepts.
const (
	JobGC       = "gc"
	JobSweep    = "sweep" // garbage collection with a full walk for orphans
	JobScrub    = "scrub"
	JobSnapshot = "snapshot"
)

// Errors returned by Trigger.
var (
	ErrBusy       = errors.New("a maintenance job is already running")
	ErrUnknownJob = errors.New("unknown maintenance job")
)

// Status is the last outcome of each job, for the Admin API and web UI. The
// error fields describe the last failure until the same job succeeds.
type Status struct {
	LastGC       *GCReport       `json:"last_gc,omitempty"`
	LastScrub    *ScrubReport    `json:"last_scrub,omitempty"`
	LastSnapshot *SnapshotReport `json:"last_snapshot,omitempty"`
	LastError    string          `json:"last_error,omitempty"`
	LastErrorJob string          `json:"last_error_job,omitempty"`
	LastErrorAt  *time.Time      `json:"last_error_at,omitempty"`
	Running      string          `json:"running,omitempty"`
}

// Observer is told about finished jobs, for metrics.
type Observer interface {
	GCDone(GCReport)
	ScrubDone(ScrubReport)
	SnapshotDone(SnapshotReport)
}

// Scheduler runs the jobs of a Service one at a time, on a schedule or on
// demand, and remembers their outcomes.
type Scheduler struct {
	svc      *Service
	schedule Schedule
	observer Observer

	run    sync.Mutex // held while a job runs: jobs never overlap
	mu     sync.Mutex // guards status and queued
	status Status
	queued string // triggered, not started yet

	triggers chan string // holds at most the queued job
}

// NewScheduler returns a Scheduler. observer may be nil.
func NewScheduler(svc *Service, schedule Schedule, observer Observer) *Scheduler {
	return &Scheduler{svc: svc, schedule: schedule, observer: observer, triggers: make(chan string, 1)}
}

// Status returns the last outcome of each job.
func (s *Scheduler) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status
	if st.Running == "" {
		st.Running = s.queued
	}
	return st
}

// Trigger starts a job in the background, executed by Run, and returns at
// once. It fails with ErrBusy while another job runs or waits.
func (s *Scheduler) Trigger(job string) error {
	switch job {
	case JobGC, JobSweep, JobScrub, JobSnapshot:
	default:
		return ErrUnknownJob
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status.Running != "" || s.queued != "" {
		return ErrBusy
	}
	s.queued = job
	s.triggers <- job // never blocks: queued was empty, so the buffer is too
	return nil
}

func (s *Scheduler) runTriggered(ctx context.Context, job string) {
	var err error
	switch job {
	case JobGC, JobSweep:
		_, err = s.CollectGarbage(ctx, job == JobSweep)
	case JobScrub:
		_, err = s.Scrub(ctx)
	case JobSnapshot:
		_, err = s.Snapshot(ctx)
	}
	s.mu.Lock()
	s.queued = ""
	s.mu.Unlock()
	s.logFailure(ctx, err)
}

func (s *Scheduler) logFailure(ctx context.Context, err error) {
	if err != nil && ctx.Err() == nil {
		s.svc.logger.Error("maintenance job failed", "error", err)
	}
}

func (s *Scheduler) begin(job string) {
	s.run.Lock()
	s.mu.Lock()
	s.status.Running = job
	s.mu.Unlock()
}

func (s *Scheduler) end(err error, record func(*Status)) {
	s.mu.Lock()
	job := s.status.Running
	s.status.Running = ""
	if err != nil {
		at := s.svc.now().UTC()
		s.status.LastError, s.status.LastErrorJob, s.status.LastErrorAt = err.Error(), job, &at
	} else {
		if s.status.LastErrorJob == job {
			s.status.LastError, s.status.LastErrorJob, s.status.LastErrorAt = "", "", nil
		}
		record(&s.status)
	}
	s.mu.Unlock()
	s.run.Unlock()
}

// CollectGarbage runs a collection now, waiting for any running job.
func (s *Scheduler) CollectGarbage(ctx context.Context, sweep bool) (GCReport, error) {
	s.begin("gc")
	r, err := s.svc.CollectGarbage(ctx, sweep)
	s.end(err, func(st *Status) { st.LastGC = &r })
	if err == nil && s.observer != nil {
		s.observer.GCDone(r)
	}
	return r, err
}

// Scrub runs a scrub now, waiting for any running job.
func (s *Scheduler) Scrub(ctx context.Context) (ScrubReport, error) {
	s.begin("scrub")
	r, err := s.svc.Scrub(ctx)
	s.end(err, func(st *Status) { st.LastScrub = &r })
	if err == nil && s.observer != nil {
		s.observer.ScrubDone(r)
	}
	return r, err
}

// Snapshot takes a metadata snapshot now, waiting for any running job.
func (s *Scheduler) Snapshot(ctx context.Context) (SnapshotReport, error) {
	s.begin("snapshot")
	r, err := s.svc.Snapshot(ctx)
	s.end(err, func(st *Status) { st.LastSnapshot = &r })
	if err == nil && s.observer != nil {
		s.observer.SnapshotDone(r)
	}
	return r, err
}

// Run executes scheduled and triggered jobs and returns when ctx is cancelled. Errors
// are recorded in Status and logged; they do not stop the schedule.
func (s *Scheduler) Run(ctx context.Context) {
	type job struct {
		every time.Duration
		run   func(context.Context) error
	}
	jobs := []job{
		{s.schedule.GC, func(ctx context.Context) error { _, err := s.CollectGarbage(ctx, false); return err }},
		{s.schedule.Sweep, func(ctx context.Context) error { _, err := s.CollectGarbage(ctx, true); return err }},
		{s.schedule.Scrub, func(ctx context.Context) error { _, err := s.Scrub(ctx); return err }},
		{s.schedule.Snapshot, func(ctx context.Context) error { _, err := s.Snapshot(ctx); return err }},
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case job := <-s.triggers:
				s.runTriggered(ctx, job)
			}
		}
	})
	for _, j := range jobs {
		if j.every <= 0 {
			continue
		}
		wg.Go(func() {
			t := time.NewTicker(j.every)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					s.logFailure(ctx, j.run(ctx))
				}
			}
		})
	}
	wg.Wait()
}
