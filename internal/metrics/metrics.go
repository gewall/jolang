// Package metrics exposes jolang's Prometheus metrics.
package metrics

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/gewall/jolang/internal/maintenance"
)

// Counts are record counts read at scrape time.
type Counts struct {
	Buckets, Keys, Objects, Uploads, Blocks, GCQueue int
}

// Metrics records request and maintenance metrics.
type Metrics struct {
	registry *prometheus.Registry

	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	bytesIn  *prometheus.CounterVec
	bytesOut *prometheus.CounterVec

	gcRuns        prometheus.Counter
	gcDeleted     prometheus.Counter
	gcFreed       prometheus.Counter
	scrubCorrupt  prometheus.Gauge
	scrubMissing  prometheus.Gauge
	scrubLast     prometheus.Gauge
	snapshotLast  prometheus.Gauge
	snapshotBytes prometheus.Gauge
}

// New registers every metric. counts is called on each scrape; nil leaves
// the record-count gauges out.
func New(counts func(context.Context) (Counts, error)) *Metrics {
	reg := prometheus.NewRegistry()
	f := func(c prometheus.Collector) { reg.MustRegister(c) }
	m := &Metrics{
		registry: reg,
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "jolang_s3_requests_total", Help: "S3 requests by operation and status class.",
		}, []string{"op", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "jolang_s3_request_duration_seconds", Help: "S3 request duration by operation.",
			Buckets: prometheus.ExponentialBuckets(0.001, 4, 10),
		}, []string{"op"}),
		bytesIn: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "jolang_s3_received_bytes_total", Help: "Request body bytes declared by clients.",
		}, []string{"op"}),
		bytesOut: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "jolang_s3_sent_bytes_total", Help: "Response body bytes sent.",
		}, []string{"op"}),
		gcRuns:        prometheus.NewCounter(prometheus.CounterOpts{Name: "jolang_gc_runs_total", Help: "Garbage collections completed."}),
		gcDeleted:     prometheus.NewCounter(prometheus.CounterOpts{Name: "jolang_gc_deleted_blocks_total", Help: "Blocks deleted by garbage collection, orphans included."}),
		gcFreed:       prometheus.NewCounter(prometheus.CounterOpts{Name: "jolang_gc_freed_bytes_total", Help: "Bytes reclaimed by garbage collection."}),
		scrubCorrupt:  prometheus.NewGauge(prometheus.GaugeOpts{Name: "jolang_scrub_corrupt_blocks", Help: "Corrupt blocks found by the last scrub."}),
		scrubMissing:  prometheus.NewGauge(prometheus.GaugeOpts{Name: "jolang_scrub_missing_blocks", Help: "Referenced blocks missing at the last scrub."}),
		scrubLast:     prometheus.NewGauge(prometheus.GaugeOpts{Name: "jolang_scrub_last_success_timestamp_seconds", Help: "When the last scrub finished."}),
		snapshotLast:  prometheus.NewGauge(prometheus.GaugeOpts{Name: "jolang_snapshot_last_success_timestamp_seconds", Help: "When the last metadata snapshot was taken."}),
		snapshotBytes: prometheus.NewGauge(prometheus.GaugeOpts{Name: "jolang_snapshot_last_bytes", Help: "Size of the last metadata snapshot."}),
	}
	for _, c := range []prometheus.Collector{
		m.requests, m.duration, m.bytesIn, m.bytesOut,
		m.gcRuns, m.gcDeleted, m.gcFreed, m.scrubCorrupt, m.scrubMissing, m.scrubLast,
		m.snapshotLast, m.snapshotBytes,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	} {
		f(c)
	}
	if counts != nil {
		f(&countsCollector{counts: counts})
	}
	return m
}

// WatchDisk adds gauges for the data disk, read at scrape time. A failing
// usage reports -1, which an alert on low space also catches.
func (m *Metrics) WatchDisk(usage func() (free, total uint64, err error)) {
	gauge := func(name, help string, pick func(free, total uint64) uint64) {
		m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, func() float64 {
			free, total, err := usage()
			if err != nil {
				return -1
			}
			return float64(pick(free, total))
		}))
	}
	gauge("jolang_disk_free_bytes", "Free space on the data disk.", func(free, _ uint64) uint64 { return free })
	gauge("jolang_disk_size_bytes", "Size of the data disk.", func(_, total uint64) uint64 { return total })
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// ObserveRequest records one S3 request.
func (m *Metrics) ObserveRequest(op string, status int, d time.Duration, bytesIn, bytesOut int64) {
	m.requests.WithLabelValues(op, strconv.Itoa(status/100)+"xx").Inc()
	m.duration.WithLabelValues(op).Observe(d.Seconds())
	if bytesIn > 0 {
		m.bytesIn.WithLabelValues(op).Add(float64(bytesIn))
	}
	if bytesOut > 0 {
		m.bytesOut.WithLabelValues(op).Add(float64(bytesOut))
	}
}

// GCDone records a garbage collection.
func (m *Metrics) GCDone(r maintenance.GCReport) {
	m.gcRuns.Inc()
	m.gcDeleted.Add(float64(r.Deleted + r.Orphans))
	m.gcFreed.Add(float64(r.FreedBytes + r.OrphansBytes))
}

// ScrubDone records a scrub.
func (m *Metrics) ScrubDone(r maintenance.ScrubReport) {
	m.scrubCorrupt.Set(float64(len(r.Corrupt)))
	m.scrubMissing.Set(float64(len(r.Missing)))
	m.scrubLast.SetToCurrentTime()
}

// SnapshotDone records a metadata snapshot.
func (m *Metrics) SnapshotDone(r maintenance.SnapshotReport) {
	m.snapshotLast.SetToCurrentTime()
	m.snapshotBytes.Set(float64(r.Bytes))
}

// countsCollector reads record counts when Prometheus scrapes.
type countsCollector struct {
	counts func(context.Context) (Counts, error)
}

var countDescs = map[string]*prometheus.Desc{
	"buckets":  prometheus.NewDesc("jolang_buckets", "Buckets.", nil, nil),
	"keys":     prometheus.NewDesc("jolang_access_keys", "Access keys.", nil, nil),
	"objects":  prometheus.NewDesc("jolang_objects", "Objects.", nil, nil),
	"uploads":  prometheus.NewDesc("jolang_multipart_uploads", "Multipart uploads in progress.", nil, nil),
	"blocks":   prometheus.NewDesc("jolang_referenced_blocks", "Distinct referenced blocks.", nil, nil),
	"gc_queue": prometheus.NewDesc("jolang_gc_queue_blocks", "Unreferenced blocks waiting for garbage collection.", nil, nil),
}

func (c *countsCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range countDescs {
		ch <- d
	}
}

func (c *countsCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, err := c.counts(ctx)
	if err != nil {
		for _, d := range countDescs {
			ch <- prometheus.NewInvalidMetric(d, err)
		}
		return
	}
	for name, v := range map[string]int{
		"buckets": n.Buckets, "keys": n.Keys, "objects": n.Objects,
		"uploads": n.Uploads, "blocks": n.Blocks, "gc_queue": n.GCQueue,
	} {
		ch <- prometheus.MustNewConstMetric(countDescs[name], prometheus.GaugeValue, float64(v))
	}
}
