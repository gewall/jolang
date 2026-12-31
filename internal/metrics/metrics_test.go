package metrics

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/block"
	"github.com/gewall/jolang/internal/maintenance"
)

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	b, _ := io.ReadAll(rec.Body)
	return string(b)
}

func TestMetrics_RequestsAndMaintenance(t *testing.T) {
	m := New(func(context.Context) (Counts, error) {
		return Counts{Buckets: 2, Keys: 3, Objects: 40, Uploads: 1, Blocks: 50, GCQueue: 6}, nil
	})
	m.ObserveRequest("PutObject", 200, 30*time.Millisecond, 1000, 0)
	m.ObserveRequest("PutObject", 200, 10*time.Millisecond, 500, 0)
	m.ObserveRequest("GetObject", 404, time.Millisecond, 0, 200)
	m.GCDone(maintenance.GCReport{Deleted: 2, FreedBytes: 100, Orphans: 1, OrphansBytes: 50})
	m.ScrubDone(maintenance.ScrubReport{Corrupt: []block.Hash{{1}}, Missing: []block.Hash{{2}, {3}}})
	m.SnapshotDone(maintenance.SnapshotReport{Bytes: 4096})

	out := scrape(t, m)
	for _, want := range []string{
		`jolang_s3_requests_total{op="PutObject",status="2xx"} 2`,
		`jolang_s3_requests_total{op="GetObject",status="4xx"} 1`,
		`jolang_s3_received_bytes_total{op="PutObject"} 1500`,
		`jolang_s3_sent_bytes_total{op="GetObject"} 200`,
		`jolang_s3_request_duration_seconds_count{op="PutObject"} 2`,
		`jolang_gc_runs_total 1`,
		`jolang_gc_deleted_blocks_total 3`,
		`jolang_gc_freed_bytes_total 150`,
		`jolang_scrub_corrupt_blocks 1`,
		`jolang_scrub_missing_blocks 2`,
		`jolang_snapshot_last_bytes 4096`,
		`jolang_objects 40`,
		`jolang_gc_queue_blocks 6`,
		`go_goroutines`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	if strings.Contains(out, "jolang_s3_received_bytes_total{op=\"GetObject\"}") {
		t.Error("a request without a body counted received bytes")
	}
}

func TestMetrics_CountsFailure(t *testing.T) {
	m := New(func(context.Context) (Counts, error) { return Counts{}, errors.New("metadata unavailable") })
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "metadata unavailable") {
		t.Fatalf("scrape with a failing count source: %d %q", rec.Code, rec.Body.String())
	}
}

func TestMetrics_WithoutCounts(t *testing.T) {
	if out := scrape(t, New(nil)); strings.Contains(out, "jolang_objects") {
		t.Fatal("record counts exported without a source")
	}
}

func TestMetrics_WatchDisk(t *testing.T) {
	var fail error
	m := New(nil)
	m.WatchDisk(func() (uint64, uint64, error) { return 30, 100, fail })
	if out := scrape(t, m); !strings.Contains(out, "jolang_disk_free_bytes 30") || !strings.Contains(out, "jolang_disk_size_bytes 100") {
		t.Fatalf("disk gauges missing:\n%s", out)
	}
	fail = errors.New("statfs failed")
	if out := scrape(t, m); !strings.Contains(out, "jolang_disk_free_bytes -1") {
		t.Fatal("a failing disk check must not look like free space")
	}
}
