// Package crash kills a real jolang process (SIGKILL) at random moments,
// again and again, and checks that nothing it acknowledged is ever lost.
//
//	go test ./test/crash -run TestKill -rounds 1000 -timeout 60m
//
// In every round, clients upload, overwrite, copy, delete and assemble
// multipart uploads while garbage collection, sweeps and snapshots run
// continuously. After the kill, the server restarts on the same data and:
//
//   - every object holds the last acknowledged version, or that of the one
//     request the kill interrupted: never anything else, never a mix;
//   - no other object exists;
//   - a scrub finds no corrupt and no missing block;
//   - bbolt finds its file consistent, and the reference counts match the
//     objects exactly.
//
// While the server is down, block files and the collection queue are
// backdated past the grace period, so that collection really deletes.
//
// Limit: a killed process loses its memory, not the kernel's page cache.
// This does not simulate a power loss; the fsync order is covered by the unit
// tests of fsstore.
package crash

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"go.etcd.io/bbolt"

	"github.com/gewall/jolang/internal/block"
)

var (
	rounds  = flag.Int("rounds", 4, "kills in total, shared by the servers")
	servers = flag.Int("servers", 2, "servers tested in parallel")
	seed    = flag.Uint64("seed", 0, "random seed; 0 picks one")
)

const (
	bucketName = "crash"
	token      = "crash-test-admin-token"
	clients    = 4
	keysPer    = 5 // per client
	mib        = 1 << 20
)

// totals show that a run tested something.
type totals struct{ acked, interrupted, committed, multipart, collected, orphans atomic.Int64 }

func TestKill(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "jolang.exe") // the suffix only matters on Windows
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/jolang")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	if *seed == 0 {
		*seed = rand.Uint64()
	}
	t.Logf("seed %d", *seed)
	var sum totals
	start := time.Now()
	t.Run("servers", func(t *testing.T) {
		for i := range *servers {
			n := *rounds / *servers
			if i < *rounds%*servers {
				n++
			}
			t.Run(strconv.Itoa(i), func(t *testing.T) {
				t.Parallel()
				w := newWorld(t, bin, rand.New(rand.NewPCG(*seed, uint64(i))), &sum)
				for r := range n {
					w.round(r)
				}
				w.start()
				w.verify("after the last kill")
				w.kill()
				w.audit()
			})
		}
	})
	t.Logf("%d kills in %s: %d requests acknowledged, %d interrupted (%d of them took effect), %d multipart uploads completed, %d blocks and %d orphans collected",
		*rounds, time.Since(start).Round(time.Second), sum.acked.Load(), sum.interrupted.Load(), sum.committed.Load(),
		sum.multipart.Load(), sum.collected.Load(), sum.orphans.Load())
	if *rounds >= 100 && !t.Failed() {
		for name, n := range map[string]int64{
			"interrupted requests": sum.interrupted.Load(), "completed multipart uploads": sum.multipart.Load(),
			"collected blocks": sum.collected.Load(), "collected orphans": sum.orphans.Load(),
		} {
			if n == 0 {
				t.Errorf("no %s in %d rounds: the test does not exercise them", name, *rounds)
			}
		}
	}
}

// version is the content of an object; nil means the object does not exist.
type version *[sha256.Size]byte

func versionOf(data []byte) version {
	sum := sha256.Sum256(data)
	return &sum
}

func same(a, b version) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func show(v version) string {
	if v == nil {
		return "absent"
	}
	return hex.EncodeToString(v[:6])
}

// record is what a client knows about one key.
type record struct {
	acked   version
	unsure  bool // the kill interrupted a request that would lead to pending
	pending version
}

// world is one server, its data directory and what must be in it.
type world struct {
	t      *testing.T
	bin    string
	dir    string
	rng    *rand.Rand
	totals *totals
	pool   [][]byte // shared contents, so that blocks deduplicate

	cmd             *exec.Cmd
	exited          chan struct{}
	killed          atomic.Bool // set before the kill: failing requests are expected from then on
	admin, endpoint string
	s3              *s3.Client
	keyID           string
	secret          string

	records map[string]*record // each key is used by one client only
}

func newWorld(t *testing.T, bin string, rng *rand.Rand, sum *totals) *world {
	w := &world{t: t, bin: bin, dir: t.TempDir(), rng: rng, totals: sum, records: map[string]*record{}}
	for range 6 {
		w.pool = append(w.pool, randomBytes(rng, 1+rng.IntN(2*mib)))
	}
	hash := sha256.Sum256([]byte(token))
	// Collection runs all the time; the shortest allowed grace period is
	// bridged by backdating files between rounds.
	config := fmt.Sprintf(`data_dir = '%s'
master_key_file = '%s'
[s3_api]
listen = '127.0.0.1:0'
[admin_api]
listen = '127.0.0.1:0'
token_sha256 = '%x'
[maintenance]
gc_interval = '40ms'
gc_grace = '1h'
sweep_interval = '70ms'
scrub_interval = '0s'
scrub_rate_mib = 0
snapshot_interval = '150ms'
snapshot_keep = 2
[limits]
requests_per_second = 0
min_free_percent = 0
`, filepath.Join(w.dir, "data"), filepath.Join(w.dir, "keys", "master.key"), hash)
	if err := os.WriteFile(w.config(), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), bin, "-c", w.config(), "init").CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	t.Cleanup(w.kill)
	w.start()
	var creds struct {
		ID     string `json:"access_key_id"`
		Secret string `json:"secret_access_key"`
	}
	w.adminCall("/v1/keys", `{"name":"crash","can_create_bucket":true}`, &creds)
	w.keyID, w.secret = creds.ID, creds.Secret
	w.connect()
	if _, err := w.s3.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(bucketName)}); err != nil {
		t.Fatal(err)
	}
	w.kill()
	return w
}

func (w *world) config() string { return filepath.Join(w.dir, "jolang.toml") }

var (
	s3Addr    = regexp.MustCompile(` s3_api=(\S+)`)
	adminAddr = regexp.MustCompile(` admin_api=(\S+)`)
	collected = regexp.MustCompile(` deleted=(\d+) .* orphans=(\d+)`)
)

// start runs the server and waits until it serves.
func (w *world) start() {
	w.t.Helper()
	w.killed.Store(false)
	w.cmd = exec.Command(w.bin, "-c", w.config(), "server") //nolint:noctx // killed by the test itself
	stderr, err := w.cmd.StderrPipe()
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.cmd.Start(); err != nil {
		w.t.Fatal(err)
	}
	ready, exited := make(chan [2]string, 1), make(chan struct{})
	w.exited = exited
	var log bytes.Buffer // read only after exited is closed
	go func() {
		defer close(exited)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := sc.Text()
			if a, b := s3Addr.FindStringSubmatch(line), adminAddr.FindStringSubmatch(line); a != nil && b != nil {
				ready <- [2]string{a[1], b[1]}
			}
			if m := collected.FindStringSubmatch(line); m != nil {
				d, _ := strconv.Atoi(m[1])
				o, _ := strconv.Atoi(m[2])
				w.totals.collected.Add(int64(d))
				w.totals.orphans.Add(int64(o))
			}
			if bytes.Contains(sc.Bytes(), []byte("level=ERROR")) && !w.killed.Load() {
				w.t.Errorf("server logged: %s", line)
			}
			if log.Len() < 4096 {
				log.WriteString(line + "\n")
			}
		}
		_ = w.cmd.Wait()
	}()
	select {
	case a := <-ready:
		w.admin = "http://" + a[1]
		w.endpoint = "http://" + a[0]
		w.connect()
	case <-exited:
		w.t.Fatalf("the server did not start:\n%s", log.String())
	case <-time.After(30 * time.Second):
		w.t.Fatal("the server did not start within 30s")
	}
}

func (w *world) connect() {
	w.s3 = s3.New(s3.Options{
		BaseEndpoint: aws.String(w.endpoint), Region: "jolang", UsePathStyle: true, RetryMaxAttempts: 1,
		Credentials: credentials.NewStaticCredentialsProvider(w.keyID, w.secret, ""),
		HTTPClient:  &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16}, Timeout: 60 * time.Second},
	})
}

// kill ends the server without any chance to clean up.
func (w *world) kill() {
	if w.cmd == nil {
		return
	}
	w.killed.Store(true)
	_ = w.cmd.Process.Kill()
	<-w.exited
	w.cmd = nil
}

func (w *world) adminCall(path, body string, out any) {
	w.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, w.admin+path, bytes.NewBufferString(body))
	if err != nil {
		w.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		w.t.Fatalf("POST %s: %s", path, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		w.t.Fatal(err)
	}
}

// round starts the server, checks what the last kill left, puts it under
// load and kills it.
func (w *world) round(n int) {
	w.t.Helper()
	w.start()
	w.verify(fmt.Sprintf("round %d", n))

	var wg sync.WaitGroup
	for c := range clients {
		cl := &client{w: w, rng: rand.New(rand.NewPCG(w.rng.Uint64(), 0))}
		for k := range keysPer {
			key := fmt.Sprintf("client-%d/key-%d", c, k)
			if w.records[key] == nil {
				w.records[key] = &record{}
			}
			cl.keys = append(cl.keys, key)
			cl.records = append(cl.records, w.records[key])
		}
		wg.Go(cl.run)
	}
	// Mostly early, when the most is in flight per unit of time.
	wait := w.rng.ExpFloat64() * 150
	if w.rng.IntN(8) == 0 { // long enough to finish multipart uploads
		wait = 500 + w.rng.Float64()*1000
	}
	time.Sleep(time.Duration(wait) * time.Millisecond)
	w.kill()
	wg.Wait()
	w.audit()
	w.backdate()
	if w.t.Failed() {
		w.t.FailNow()
	}
}

// client works on its own keys, one request at a time, until the kill.
type client struct {
	w       *world
	rng     *rand.Rand
	keys    []string
	records []*record
}

func (c *client) run() {
	for !c.w.killed.Load() {
		i := c.rng.IntN(len(c.keys))
		key, rec := c.keys[i], c.records[i]
		switch p := c.rng.IntN(100); {
		case p < 30:
			c.put(key, rec, randomBytes(c.rng, c.rng.IntN(6<<10))) // around the inline limit
		case p < 55:
			c.put(key, rec, c.w.pool[c.rng.IntN(len(c.w.pool))])
		case p < 65:
			c.put(key, rec, randomBytes(c.rng, c.rng.IntN(5*mib/2)))
		case p < 80:
			c.do(key, rec, nil, func(ctx context.Context) error {
				_, err := c.w.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucketName), Key: aws.String(key)})
				return err
			})
		case p < 93:
			src := c.rng.IntN(len(c.keys))
			if src == i || c.records[src].acked == nil || c.records[src].unsure {
				continue
			}
			c.do(key, rec, c.records[src].acked, func(ctx context.Context) error {
				_, err := c.w.s3.CopyObject(ctx, &s3.CopyObjectInput{
					Bucket: aws.String(bucketName), Key: aws.String(key), CopySource: aws.String(bucketName + "/" + c.keys[src]),
				})
				return err
			})
		default:
			c.multipart(key, rec)
		}
	}
}

func (c *client) put(key string, rec *record, data []byte) {
	c.do(key, rec, versionOf(data), func(ctx context.Context) error {
		_, err := c.w.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucketName), Key: aws.String(key), Body: bytes.NewReader(data)})
		return err
	})
}

func (c *client) multipart(key string, rec *record) {
	ctx := context.Background()
	up, err := c.w.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(bucketName), Key: aws.String(key)})
	if !c.ok("create upload", err) {
		return
	}
	first := bytes.Repeat(randomBytes(c.rng, mib), 5) // one block, five times
	parts := [][]byte{first, randomBytes(c.rng, 1+c.rng.IntN(mib))}
	var done []types.CompletedPart
	for i, p := range parts {
		n := aws.Int32(int32(i + 1))
		out, err := c.w.s3.UploadPart(ctx, &s3.UploadPartInput{
			Bucket: aws.String(bucketName), Key: aws.String(key), UploadId: up.UploadId, PartNumber: n, Body: bytes.NewReader(p),
		})
		if !c.ok("upload part", err) {
			return
		}
		done = append(done, types.CompletedPart{PartNumber: n, ETag: out.ETag})
	}
	c.do(key, rec, versionOf(bytes.Join(parts, nil)), func(ctx context.Context) error {
		_, err := c.w.s3.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
			Bucket: aws.String(bucketName), Key: aws.String(key), UploadId: up.UploadId,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: done},
		})
		if err == nil {
			c.w.totals.multipart.Add(1)
		}
		return err
	})
}

// do sends a request that turns key into next, and records the outcome.
func (c *client) do(key string, rec *record, next version, request func(context.Context) error) {
	if c.ok(key, request(context.Background())) {
		rec.acked = next
		c.w.totals.acked.Add(1)
		return
	}
	rec.pending, rec.unsure = next, true
	c.w.totals.interrupted.Add(1)
}

// ok reports whether a request succeeded. Only the kill may make one fail,
// and only by cutting its connection: an error response is always a bug.
func (c *client) ok(what string, err error) bool {
	if err == nil {
		return true
	}
	var api smithy.APIError
	if !c.w.killed.Load() || errors.As(err, &api) {
		c.w.t.Errorf("%s failed although the server was up: %v", what, err)
		c.w.killed.Store(true) // stop the other clients
	}
	return false
}

// verify compares every object with what was acknowledged.
func (w *world) verify(when string) {
	w.t.Helper()
	ctx := context.Background()
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for key, rec := range w.records {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			got, err := w.read(ctx, key)
			switch {
			case err != nil:
				w.t.Errorf("%s: read %s: %v", when, key, err)
			case same(got, rec.acked):
			case rec.unsure && same(got, rec.pending):
				w.totals.committed.Add(1)
			default:
				w.t.Errorf("%s: %s is %s, want %s (interrupted: %t, to %s)", when, key, show(got), show(rec.acked), rec.unsure, show(rec.pending))
			}
			*rec = record{acked: got}
		})
	}
	wg.Wait()

	list, err := w.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucketName)})
	if err != nil {
		w.t.Fatalf("%s: list: %v", when, err)
	}
	want := 0
	for _, rec := range w.records {
		if rec.acked != nil {
			want++
		}
	}
	if len(list.Contents) != want {
		w.t.Errorf("%s: %d objects listed, want %d", when, len(list.Contents), want)
	}

	var scrub struct{ Corrupt, Missing []string }
	w.adminCall("/v1/maintenance/scrub", "", &scrub)
	if len(scrub.Corrupt)+len(scrub.Missing) > 0 {
		w.t.Errorf("%s: scrub found corrupt %v, missing %v", when, scrub.Corrupt, scrub.Missing)
	}

	uploads, err := w.s3.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String(bucketName)})
	if err != nil {
		w.t.Fatalf("%s: list uploads: %v", when, err)
	}
	for _, u := range uploads.Uploads { // left behind by interrupted clients
		if _, err := w.s3.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(bucketName), Key: u.Key, UploadId: u.UploadId}); err != nil {
			w.t.Errorf("%s: abort: %v", when, err)
		}
	}
	if w.t.Failed() {
		w.t.FailNow()
	}
}

func (w *world) read(ctx context.Context, key string) (version, error) {
	out, err := w.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucketName), Key: aws.String(key)})
	var missing *types.NoSuchKey
	if errors.As(err, &missing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	data, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, err
	}
	return versionOf(data), nil
}

// audit checks meta.db while the server is down.
func (w *world) audit() {
	w.t.Helper()
	db := w.openMeta()
	defer db.Close()
	want := map[string]uint64{}
	err := db.View(func(tx *bbolt.Tx) error {
		for err := range tx.Check() {
			w.t.Errorf("meta.db is inconsistent: %v", err)
		}
		for _, name := range []string{"objects", "parts"} { // both store their blocks the same way
			if err := tx.Bucket([]byte(name)).ForEach(func(k, v []byte) error {
				var o struct {
					Blocks []block.Ref `json:"blocks"`
				}
				if err := json.Unmarshal(v, &o); err != nil {
					return fmt.Errorf("%s %q: %w", name, k, err)
				}
				for _, b := range o.Blocks {
					want[string(b.Hash[:])]++
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return tx.Bucket([]byte("block_refs")).ForEach(func(k, v []byte) error {
			if n := binary.BigEndian.Uint64(v); n != want[string(k)] {
				w.t.Errorf("block %x has reference count %d, but %d references", k[:6], n, want[string(k)])
			}
			delete(want, string(k))
			return nil
		})
	})
	for h := range want {
		w.t.Errorf("block %x is used but has no reference count", h[:6])
	}
	if err != nil {
		w.t.Errorf("audit: %v", err)
	}
}

func (w *world) openMeta() *bbolt.DB {
	w.t.Helper()
	db, err := bbolt.Open(filepath.Join(w.dir, "data", "meta.db"), 0o600, &bbolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		w.t.Fatal(err)
	}
	return db
}

// backdate makes all blocks and queued garbage two hours older.
func (w *world) backdate() {
	w.t.Helper()
	old := time.Now().Add(-2 * time.Hour)
	err := filepath.WalkDir(filepath.Join(w.dir, "data", "blocks"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chtimes(p, old, old)
	})
	if err != nil {
		w.t.Fatal(err)
	}
	db := w.openMeta()
	defer db.Close()
	err = db.Update(func(tx *bbolt.Tx) error {
		queue := tx.Bucket([]byte("gc_queue"))
		var hashes [][]byte
		if err := queue.ForEach(func(k, _ []byte) error { hashes = append(hashes, bytes.Clone(k)); return nil }); err != nil {
			return err
		}
		for _, h := range hashes {
			if err := queue.Put(h, binary.BigEndian.AppendUint64(nil, uint64(old.UnixNano()))); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		w.t.Fatal(err)
	}
}

func randomBytes(rng *rand.Rand, n int) []byte {
	b := make([]byte, n+8)
	for i := 0; i < n; i += 8 {
		binary.LittleEndian.PutUint64(b[i:], rng.Uint64())
	}
	return b[:n]
}
