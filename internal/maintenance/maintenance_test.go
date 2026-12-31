package maintenance

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/block"
)

var now = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

const grace = 24 * time.Hour

type fakeRefs struct {
	refs      map[block.Hash]uint64
	queue     map[block.Hash]time.Time // when the block became unreferenced
	forgotten []block.Hash
	err       error // returned by every call when set
	forgetErr error
}

func newFakeRefs() *fakeRefs {
	return &fakeRefs{refs: map[block.Hash]uint64{}, queue: map[block.Hash]time.Time{}}
}

func (f *fakeRefs) Collectable(_ context.Context, h block.Hash, cutoff time.Time) (bool, error) {
	since, queued := f.queue[h]
	return f.refs[h] == 0 && (!queued || since.Before(cutoff)), f.err
}

func (f *fakeRefs) GCQueue(_ context.Context, cutoff time.Time) ([]block.Hash, error) {
	var out []block.Hash
	for h, since := range f.queue {
		if since.Before(cutoff) {
			out = append(out, h)
		}
	}
	slices.SortFunc(out, func(a, b block.Hash) int { return bytes.Compare(a[:], b[:]) })
	return out, f.err
}

func (f *fakeRefs) ForgetGC(_ context.Context, h block.Hash) error {
	if f.forgetErr != nil {
		return f.forgetErr
	}
	f.forgotten = append(f.forgotten, h)
	delete(f.queue, h)
	return nil
}

func (f *fakeRefs) ScanRefs(_ context.Context, fn func(block.Hash, uint64) error) error {
	if f.err != nil {
		return f.err
	}
	for h, n := range f.refs {
		if err := fn(h, n); err != nil {
			return err
		}
	}
	return nil
}

type file struct {
	data    []byte
	mod     time.Time
	corrupt bool
}

type fakeBlocks struct {
	files     map[block.Hash]*file
	deleted   []block.Hash
	deleteErr error
	getErr    error
	walkErr   error
	existsErr error
	vanish    block.Hash // Get reports it missing, as if GC raced the walk
}

func newFakeBlocks() *fakeBlocks { return &fakeBlocks{files: map[block.Hash]*file{}} }

func (f *fakeBlocks) add(content string, mod time.Time) block.Hash {
	h := block.Sum([]byte(content))
	f.files[h] = &file{data: []byte(content), mod: mod}
	return h
}

func (f *fakeBlocks) Get(_ context.Context, h block.Hash) ([]byte, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	fl, ok := f.files[h]
	if !ok || h == f.vanish {
		return nil, block.ErrNotFound
	}
	if fl.corrupt {
		return nil, block.ErrCorrupt
	}
	return fl.data, nil
}

func (f *fakeBlocks) Exists(_ context.Context, h block.Hash) (bool, error) {
	_, ok := f.files[h]
	return ok, f.existsErr
}

func (f *fakeBlocks) Delete(_ context.Context, h block.Hash, cutoff time.Time) (int64, bool, error) {
	if f.deleteErr != nil {
		return 0, false, f.deleteErr
	}
	fl, ok := f.files[h]
	if !ok {
		return 0, true, nil
	}
	if !fl.mod.Before(cutoff) {
		return 0, false, nil
	}
	delete(f.files, h)
	f.deleted = append(f.deleted, h)
	return int64(len(fl.data)), true, nil
}

func (f *fakeBlocks) Walk(_ context.Context, fn func(block.Info) error) error {
	if f.walkErr != nil {
		return f.walkErr
	}
	var hs []block.Hash
	for h := range f.files {
		hs = append(hs, h)
	}
	slices.SortFunc(hs, func(a, b block.Hash) int { return bytes.Compare(a[:], b[:]) })
	for _, h := range hs {
		fl, ok := f.files[h]
		if !ok {
			continue
		}
		if err := fn(block.Info{Hash: h, Size: int64(len(fl.data)), Modified: fl.mod}); err != nil {
			return err
		}
	}
	return nil
}

type fakeSnap struct {
	content string
	err     error
}

func (f fakeSnap) Snapshot(_ context.Context, w io.Writer) (int64, error) {
	if f.err != nil {
		return 0, f.err
	}
	n, err := io.WriteString(w, f.content)
	return int64(n), err
}

func newService(refs *fakeRefs, blocks *fakeBlocks, cfg Config) *Service {
	if cfg.Grace == 0 {
		cfg.Grace = grace
	}
	return NewService(refs, blocks, fakeSnap{content: "bbolt bytes"}, cfg,
		slog.New(slog.DiscardHandler), func() time.Time { return now })
}

func TestCollectGarbage_Queue(t *testing.T) {
	refs, blocks := newFakeRefs(), newFakeBlocks()
	old := now.Add(-48 * time.Hour)
	garbage := blocks.add("garbage", old)
	reused := blocks.add("reused by an upload just now", now.Add(-time.Minute))
	revived := blocks.add("referenced again", old)
	gone := block.Sum([]byte("file already gone"))
	fresh := blocks.add("unreferenced an hour ago", old)
	for _, h := range []block.Hash{garbage, reused, revived, gone} {
		refs.queue[h] = old
	}
	refs.queue[fresh] = now.Add(-time.Hour) // inside the grace period
	refs.refs[revived] = 1

	r, err := newService(refs, blocks, Config{}).CollectGarbage(t.Context(), false)
	if err != nil {
		t.Fatalf("CollectGarbage: %v", err)
	}

	if !slices.Equal(blocks.deleted, []block.Hash{garbage}) {
		t.Fatalf("deleted %v, want only the old unreferenced block", blocks.deleted)
	}
	if r.Deleted != 1 || r.FreedBytes != int64(len("garbage")) || r.Kept != 2 {
		t.Fatalf("report = %+v", r)
	}
	slices.SortFunc(refs.forgotten, func(a, b block.Hash) int { return bytes.Compare(a[:], b[:]) })
	want := []block.Hash{garbage, gone}
	slices.SortFunc(want, func(a, b block.Hash) int { return bytes.Compare(a[:], b[:]) })
	if !slices.Equal(refs.forgotten, want) {
		t.Fatalf("forgot %v, want the deleted and the missing block", refs.forgotten)
	}
	if _, ok := refs.queue[reused]; !ok {
		t.Fatal("the reused block left the queue; it must stay until its upload commits or ages out")
	}
}

func TestCollectGarbage_SweepFindsOrphans(t *testing.T) {
	refs, blocks := newFakeRefs(), newFakeBlocks()
	old := now.Add(-48 * time.Hour)
	orphan := blocks.add("written by a crashed upload", old)
	recent := blocks.add("written by an upload in progress", now.Add(-time.Hour))
	live := blocks.add("in use", old)
	refs.refs[live] = 3
	released := blocks.add("its object was deleted a minute ago", old)
	refs.queue[released] = now.Add(-time.Minute)

	without, err := newService(refs, blocks, Config{}).CollectGarbage(t.Context(), false)
	if err != nil || without.Orphans != 0 || len(blocks.deleted) != 0 {
		t.Fatalf("without sweep: %+v, %v; deleted %v", without, err, blocks.deleted)
	}
	r, err := newService(refs, blocks, Config{}).CollectGarbage(t.Context(), true)
	if err != nil {
		t.Fatalf("CollectGarbage with sweep: %v", err)
	}
	if !slices.Equal(blocks.deleted, []block.Hash{orphan}) || r.Orphans != 1 || !r.Swept ||
		r.OrphansBytes != int64(len("written by a crashed upload")) {
		t.Fatalf("report %+v, deleted %v; want only the old orphan", r, blocks.deleted)
	}
	if _, ok := blocks.files[recent]; !ok {
		t.Fatal("a recent unreferenced block was swept")
	}
	if _, ok := blocks.files[released]; !ok {
		t.Fatal("a block released within the grace period was swept")
	}
}

func TestCollectGarbage_Errors(t *testing.T) {
	boom := errors.New("boom")
	old := now.Add(-48 * time.Hour)
	tests := []struct {
		name  string
		setup func(*fakeRefs, *fakeBlocks)
		sweep bool
	}{
		{"queue fails", func(r *fakeRefs, _ *fakeBlocks) { r.err = boom }, false},
		{"delete fails", func(r *fakeRefs, b *fakeBlocks) {
			r.queue[b.add("x", old)] = old
			b.deleteErr = boom
		}, false},
		{"forget fails", func(r *fakeRefs, b *fakeBlocks) {
			r.queue[b.add("x", old)] = old
			r.forgetErr = boom
		}, false},
		{"walk fails", func(_ *fakeRefs, b *fakeBlocks) { b.walkErr = boom }, true},
		{"delete fails during the sweep", func(_ *fakeRefs, b *fakeBlocks) {
			b.add("x", old)
			b.deleteErr = boom
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refs, blocks := newFakeRefs(), newFakeBlocks()
			tt.setup(refs, blocks)
			if _, err := newService(refs, blocks, Config{}).CollectGarbage(t.Context(), tt.sweep); !errors.Is(err, boom) {
				t.Fatalf("got %v, want boom", err)
			}
		})
	}
}

func TestScrub(t *testing.T) {
	refs, blocks := newFakeRefs(), newFakeBlocks()
	good := blocks.add("good", now)
	bad := blocks.add("bit rot", now)
	blocks.files[bad].corrupt = true
	vanished := blocks.add("collected during the walk", now)
	blocks.vanish = vanished
	missing := block.Sum([]byte("referenced but lost"))
	refs.refs[good], refs.refs[missing] = 1, 1

	r, err := newService(refs, blocks, Config{}).Scrub(t.Context())
	if err != nil {
		t.Fatalf("Scrub: %v", err)
	}
	if r.Checked != 2 || r.Bytes != int64(len("good")) || r.Healthy() ||
		!slices.Equal(r.Corrupt, []block.Hash{bad}) || !slices.Equal(r.Missing, []block.Hash{missing}) {
		t.Fatalf("report = %+v", r)
	}

	clean, err := newService(newFakeRefs(), newFakeBlocks(), Config{}).Scrub(t.Context())
	if err != nil || !clean.Healthy() {
		t.Fatalf("empty store: %+v, %v", clean, err)
	}
}

func TestScrub_Errors(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name  string
		setup func(*fakeRefs, *fakeBlocks)
	}{
		{"walk fails", func(_ *fakeRefs, b *fakeBlocks) { b.walkErr = boom }},
		{"read fails", func(_ *fakeRefs, b *fakeBlocks) { b.add("x", now); b.getErr = boom }},
		{"reference scan fails", func(r *fakeRefs, _ *fakeBlocks) { r.err = boom }},
		{"existence check fails", func(r *fakeRefs, b *fakeBlocks) { r.refs[block.Sum(nil)] = 1; b.existsErr = boom }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refs, blocks := newFakeRefs(), newFakeBlocks()
			tt.setup(refs, blocks)
			if _, err := newService(refs, blocks, Config{}).Scrub(t.Context()); !errors.Is(err, boom) {
				t.Fatalf("got %v, want boom", err)
			}
		})
	}
}

func TestScrub_Throttles(t *testing.T) {
	blocks := newFakeBlocks()
	blocks.add(strings.Repeat("a", 1000), now)
	blocks.add(strings.Repeat("b", 1000), now)
	s := newService(newFakeRefs(), blocks, Config{ScrubBytesPerSecond: 1000})
	var slept []time.Duration
	s.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }

	if _, err := s.Scrub(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The clock is frozen, so each block is due one second after the last.
	if !slices.Equal(slept, []time.Duration{time.Second, 2 * time.Second}) {
		t.Fatalf("slept %v, want 1s then 2s", slept)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := sleepCtx(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("sleepCtx with a cancelled context = %v", err)
	}
	if err := sleepCtx(t.Context(), time.Nanosecond); err != nil {
		t.Fatalf("sleepCtx = %v", err)
	}
}

func TestSnapshot_WritesAndPrunes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "snapshots")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"meta-20261201T000000Z.db", "meta-20261210T000000Z.db", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := newService(newFakeRefs(), newFakeBlocks(), Config{SnapshotDir: dir, SnapshotKeep: 2})

	r, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if want := filepath.Join(dir, "meta-20261222T120000Z.db"); r.Path != want || r.Bytes != int64(len("bbolt bytes")) {
		t.Fatalf("report = %+v, want path %s", r, want)
	}
	if got, _ := os.ReadFile(r.Path); string(got) != "bbolt bytes" {
		t.Fatalf("snapshot content %q", got)
	}
	var names []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"meta-20261210T000000Z.db", "meta-20261222T120000Z.db", "notes.txt"}) {
		t.Fatalf("directory holds %v: want the two newest snapshots and the unrelated file", names)
	}
	if len(r.Removed) != 1 || !strings.HasSuffix(r.Removed[0], "meta-20261201T000000Z.db") {
		t.Fatalf("removed %v", r.Removed)
	}
}

func TestSnapshot_FailureLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	s := newService(newFakeRefs(), newFakeBlocks(), Config{SnapshotDir: dir, SnapshotKeep: 3})
	s.snap = fakeSnap{err: errors.New("disk full")}

	if _, err := s.Snapshot(t.Context()); err == nil {
		t.Fatal("Snapshot succeeded although writing failed")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("a failed snapshot left %d files", len(entries))
	}

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.cfg.SnapshotDir = filepath.Join(file, "snapshots")
	if _, err := s.Snapshot(t.Context()); err == nil {
		t.Fatal("Snapshot into a path under a file succeeded")
	}
}

type recordingObserver struct {
	mu                    sync.Mutex
	gc, scrubs, snapshots int
}

func (o *recordingObserver) GCDone(GCReport)             { o.mu.Lock(); o.gc++; o.mu.Unlock() }
func (o *recordingObserver) ScrubDone(ScrubReport)       { o.mu.Lock(); o.scrubs++; o.mu.Unlock() }
func (o *recordingObserver) SnapshotDone(SnapshotReport) { o.mu.Lock(); o.snapshots++; o.mu.Unlock() }

func TestScheduler_RecordsOutcomes(t *testing.T) {
	refs, blocks := newFakeRefs(), newFakeBlocks()
	obs := &recordingObserver{}
	sched := NewScheduler(newService(refs, blocks, Config{SnapshotDir: t.TempDir(), SnapshotKeep: 1}), Schedule{}, obs)

	if _, err := sched.CollectGarbage(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.Scrub(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	st := sched.Status()
	if st.LastGC == nil || st.LastScrub == nil || st.LastSnapshot == nil || st.LastError != "" || st.Running != "" {
		t.Fatalf("status = %+v", st)
	}
	if obs.gc != 1 || obs.scrubs != 1 || obs.snapshots != 1 {
		t.Fatalf("observer saw %+v", obs)
	}

	refs.err = errors.New("metadata unavailable")
	if _, err := sched.CollectGarbage(t.Context(), false); err == nil {
		t.Fatal("failure not reported")
	}
	if st := sched.Status(); st.LastError == "" || st.LastGC == nil {
		t.Fatalf("after a failure, status = %+v: want the error and the last good report", st)
	}
}

func TestScheduler_RunsOnScheduleUntilCancelled(t *testing.T) {
	obs := &recordingObserver{}
	svc := newService(newFakeRefs(), newFakeBlocks(), Config{SnapshotDir: t.TempDir(), SnapshotKeep: 1})
	sched := NewScheduler(svc, Schedule{GC: 5 * time.Millisecond, Sweep: 7 * time.Millisecond,
		Scrub: 11 * time.Millisecond, Snapshot: 13 * time.Millisecond}, obs)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sched.Run(ctx); close(done) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		obs.mu.Lock()
		ok := obs.gc >= 2 && obs.scrubs >= 1 && obs.snapshots >= 1
		obs.mu.Unlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scheduled jobs did not run")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestScheduler_LogsFailedScheduledJobs(t *testing.T) {
	var logs bytes.Buffer
	refs := newFakeRefs()
	refs.err = errors.New("metadata unavailable")
	svc := NewService(refs, newFakeBlocks(), fakeSnap{}, Config{Grace: grace},
		slog.New(slog.NewTextHandler(&syncWriter{w: &logs}, nil)), func() time.Time { return now })
	sched := NewScheduler(svc, Schedule{GC: 5 * time.Millisecond}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sched.Run(ctx); close(done) }()

	deadline := time.Now().Add(5 * time.Second)
	for sched.Status().LastError == "" {
		if time.Now().After(deadline) {
			t.Fatal("no failure recorded")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if !strings.Contains(logs.String(), "maintenance job failed") {
		t.Fatalf("failure not logged: %q", logs.String())
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func TestScheduler_Trigger(t *testing.T) {
	obs := &recordingObserver{}
	refs := newFakeRefs()
	svc := newService(refs, newFakeBlocks(), Config{SnapshotDir: t.TempDir(), SnapshotKeep: 1})
	sched := NewScheduler(svc, Schedule{}, obs)

	if err := sched.Trigger("format-disk"); !errors.Is(err, ErrUnknownJob) {
		t.Fatalf("unknown job = %v", err)
	}
	// Run has not started: the job waits, is visible, and blocks others.
	if err := sched.Trigger(JobScrub); err != nil {
		t.Fatal(err)
	}
	if got := sched.Status().Running; got != JobScrub {
		t.Fatalf("Running = %q, want the queued job", got)
	}
	if err := sched.Trigger(JobGC); !errors.Is(err, ErrBusy) {
		t.Fatalf("second trigger = %v, want ErrBusy", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sched.Run(ctx); close(done) }()
	idle := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for sched.Status().Running != "" {
			if time.Now().After(deadline) {
				t.Fatal("job did not finish")
			}
			time.Sleep(time.Millisecond)
		}
	}
	idle()
	for _, job := range []string{JobSweep, JobSnapshot, JobGC} {
		if err := sched.Trigger(job); err != nil {
			t.Fatalf("Trigger(%s): %v", job, err)
		}
		idle()
	}
	cancel()
	<-done
	if obs.gc != 2 || obs.scrubs != 1 || obs.snapshots != 1 {
		t.Fatalf("observer saw %+v", obs)
	}
}

func TestScheduler_ErrorClearsWhenTheSameJobSucceeds(t *testing.T) {
	refs := newFakeRefs()
	sched := NewScheduler(newService(refs, newFakeBlocks(), Config{SnapshotDir: t.TempDir(), SnapshotKeep: 1}), Schedule{}, nil)
	refs.err = errors.New("metadata unavailable")
	_, _ = sched.CollectGarbage(t.Context(), false)
	if st := sched.Status(); st.LastErrorJob != JobGC || st.LastErrorAt == nil {
		t.Fatalf("status = %+v", st)
	}
	refs.err = nil
	if _, err := sched.Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if sched.Status().LastError == "" {
		t.Fatal("another job's success hid the failure")
	}
	if _, err := sched.CollectGarbage(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if st := sched.Status(); st.LastError != "" || st.LastErrorAt != nil {
		t.Fatalf("error not cleared: %+v", st)
	}
}
