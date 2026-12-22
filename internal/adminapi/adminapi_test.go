package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/keys"
	"github.com/gewall/jolang/internal/maintenance"
	"github.com/gewall/jolang/internal/meta"
)

const token = "admin-token-for-tests"

var created = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

type fakeKeys struct {
	keys      map[string]meta.AccessKey
	createErr error
}

func (f *fakeKeys) Create(_ context.Context, name string, can bool) (keys.Credentials, error) {
	if f.createErr != nil {
		return keys.Credentials{}, f.createErr
	}
	f.keys["JKNEW"] = meta.AccessKey{ID: "JKNEW", Name: name, CanCreateBucket: can, CreatedAt: created}
	return keys.Credentials{AccessKeyID: "JKNEW", SecretAccessKey: "s3cr3t"}, nil
}

func (f *fakeKeys) Get(_ context.Context, id string) (meta.AccessKey, error) {
	k, ok := f.keys[id]
	if !ok {
		return meta.AccessKey{}, meta.ErrKeyNotFound
	}
	return k, nil
}

func (f *fakeKeys) List(context.Context) ([]meta.AccessKey, error) {
	var out []meta.AccessKey
	for _, k := range f.keys {
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b meta.AccessKey) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (f *fakeKeys) Delete(_ context.Context, id string) error {
	if _, ok := f.keys[id]; !ok {
		return meta.ErrKeyNotFound
	}
	delete(f.keys, id)
	return nil
}

type fakeBuckets struct {
	buckets map[string]meta.Bucket
	listErr error
}

func (f *fakeBuckets) Create(_ context.Context, c bucket.Caller, name string) error {
	if err := bucket.ValidateName(name); err != nil {
		return err
	}
	if _, ok := f.buckets[name]; ok {
		return bucket.ErrAlreadyExists
	}
	f.buckets[name] = meta.Bucket{Name: name, CreatedAt: created, Grants: map[string]meta.Permission{c.AccessKeyID: meta.PermAll}}
	return nil
}

func (f *fakeBuckets) ListAll(context.Context) ([]meta.Bucket, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []meta.Bucket
	for _, b := range f.buckets {
		out = append(out, b)
	}
	return out, nil
}

func (f *fakeBuckets) Grant(_ context.Context, name, key string, p meta.Permission) error {
	b, ok := f.buckets[name]
	if !ok {
		return meta.ErrBucketNotFound
	}
	if p == 0 {
		delete(b.Grants, key)
	} else {
		b.Grants[key] = p
	}
	return nil
}

type fakeMaintenance struct {
	err   error
	sweep bool
}

func (f *fakeMaintenance) CollectGarbage(_ context.Context, sweep bool) (maintenance.GCReport, error) {
	f.sweep = sweep
	return maintenance.GCReport{Deleted: 3, Swept: sweep}, f.err
}

func (f *fakeMaintenance) Scrub(context.Context) (maintenance.ScrubReport, error) {
	return maintenance.ScrubReport{Checked: 7}, f.err
}

func (f *fakeMaintenance) Snapshot(context.Context) (maintenance.SnapshotReport, error) {
	return maintenance.SnapshotReport{Path: "/data/snapshots/meta-x.db"}, f.err
}

func (f *fakeMaintenance) Status() maintenance.Status {
	return maintenance.Status{LastGC: &maintenance.GCReport{Deleted: 1}}
}

type harness struct {
	keys    *fakeKeys
	buckets *fakeBuckets
	maint   *fakeMaintenance
	logs    strings.Builder
	h       http.Handler
	opts    Options
}

func newHarness() *harness {
	hs := &harness{
		keys:    &fakeKeys{keys: map[string]meta.AccessKey{"JKOWNER": {ID: "JKOWNER", Name: "owner", CreatedAt: created}}},
		buckets: &fakeBuckets{buckets: map[string]meta.Bucket{}},
		maint:   &fakeMaintenance{},
	}
	hs.opts = Options{
		TokenSHA256: HashToken(token), Keys: hs.keys, Buckets: hs.buckets, Maintenance: hs.maint,
		Stats:   func(context.Context) (any, error) { return map[string]int{"objects": 42}, nil },
		Metrics: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("jolang_objects 42\n")) }),
		Version: "v-test", Logger: slog.New(slog.NewTextHandler(&hs.logs, nil)),
		Now: func() time.Time { return created },
	}
	hs.h = NewHandler(hs.opts)
	return hs
}

func (hs *harness) do(method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, r)
	return rec
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("response %q is not JSON: %v", rec.Body.String(), err)
	}
	return v
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d (body %s)", rec.Code, status, rec.Body.String())
	}
	if code != "" {
		if got := decode[map[string]string](t, rec)["code"]; got != code {
			t.Fatalf("code = %q, want %q", got, code)
		}
	}
}

func TestAuthentication(t *testing.T) {
	hs := newHarness()
	tests := []struct {
		name, header string
	}{
		{"no header", ""},
		{"wrong token", "Bearer nope"},
		{"not a bearer token", "Basic " + token},
		{"token without scheme", token},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/v1/keys", nil)
			if tt.header != "" {
				r.Header.Set("Authorization", tt.header)
			}
			rec := httptest.NewRecorder()
			hs.h.ServeHTTP(rec, r)
			wantStatus(t, rec, http.StatusUnauthorized, "Unauthorized")
			if rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("401 without WWW-Authenticate")
			}
		})
	}
	if !strings.Contains(hs.logs.String(), "status=401") {
		t.Fatalf("rejected calls not audited: %q", hs.logs.String())
	}
}

func TestDisabledWithoutToken(t *testing.T) {
	hs := newHarness()
	hs.opts.TokenSHA256 = ""
	hs.h = NewHandler(hs.opts)

	wantStatus(t, hs.do("GET", "/v1/keys", ""), http.StatusForbidden, "AdminDisabled")

	hs.opts.TokenSHA256 = "not-hex"
	hs.h = NewHandler(hs.opts)
	wantStatus(t, hs.do("GET", "/v1/keys", ""), http.StatusForbidden, "AdminDisabled")
}

func TestHealthAndMetricsNeedNoToken(t *testing.T) {
	hs := newHarness()
	for path, want := range map[string]string{"/health": `"status":"ok"`, "/metrics": "jolang_objects 42"} {
		rec := httptest.NewRecorder()
		hs.h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("GET %s = %d %q", path, rec.Code, rec.Body.String())
		}
	}

	hs.opts.Metrics = nil
	hs.h = NewHandler(hs.opts)
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("/metrics without a handler = %d, want 404", rec.Code)
	}
}

func TestStatus(t *testing.T) {
	hs := newHarness()
	rec := hs.do("GET", "/v1/status", "")
	wantStatus(t, rec, http.StatusOK, "")
	st := decode[map[string]any](t, rec)
	if st["version"] != "v-test" || st["uptime"] != "0s" || st["stats"].(map[string]any)["objects"] != 42.0 || st["maintenance"] == nil {
		t.Fatalf("status = %v", st)
	}

	hs.opts.Stats = func(context.Context) (any, error) { return nil, errors.New("metadata unavailable") }
	hs.h = NewHandler(hs.opts)
	wantStatus(t, hs.do("GET", "/v1/status", ""), http.StatusInternalServerError, "InternalError")
	if !strings.Contains(hs.logs.String(), "metadata unavailable") {
		t.Fatal("internal error not logged")
	}

	hs.opts.Stats = nil
	hs.h = NewHandler(hs.opts)
	if st := decode[map[string]any](t, hs.do("GET", "/v1/status", "")); st["stats"] != nil {
		t.Fatalf("stats reported without a source: %v", st)
	}
}

func TestKeys(t *testing.T) {
	hs := newHarness()

	rec := hs.do("POST", "/v1/keys", `{"name":"laptop","can_create_bucket":true}`)
	wantStatus(t, rec, http.StatusCreated, "")
	if c := decode[map[string]string](t, rec); c["access_key_id"] != "JKNEW" || c["secret_access_key"] != "s3cr3t" {
		t.Fatalf("created = %v", c)
	}
	if k := hs.keys.keys["JKNEW"]; k.Name != "laptop" || !k.CanCreateBucket {
		t.Fatalf("stored key = %+v", k)
	}

	list := decode[[]keyJSON](t, hs.do("GET", "/v1/keys", ""))
	if len(list) != 2 || list[0].ID != "JKNEW" || strings.Contains(hs.do("GET", "/v1/keys", "").Body.String(), "s3cr3t") {
		t.Fatalf("list = %+v (secrets must never be listed)", list)
	}

	wantStatus(t, hs.do("DELETE", "/v1/keys/JKNEW", ""), http.StatusNoContent, "")
	wantStatus(t, hs.do("DELETE", "/v1/keys/JKNEW", ""), http.StatusNotFound, "KeyNotFound")
	wantStatus(t, hs.do("POST", "/v1/keys", `{"name":"x","admin":true}`), http.StatusBadRequest, "BadRequest")
	wantStatus(t, hs.do("POST", "/v1/keys", `not json`), http.StatusBadRequest, "BadRequest")
	hs.keys.createErr = keys.ErrInvalidName
	wantStatus(t, hs.do("POST", "/v1/keys", `{"name":""}`), http.StatusBadRequest, "InvalidKeyName")
}

func TestBucketsAndGrants(t *testing.T) {
	hs := newHarness()
	hs.keys.keys["JKREADER"] = meta.AccessKey{ID: "JKREADER"}

	wantStatus(t, hs.do("POST", "/v1/buckets", `{"name":"photos","owner":"JKOWNER"}`), http.StatusCreated, "")
	wantStatus(t, hs.do("POST", "/v1/buckets", `{"name":"photos","owner":"JKOWNER"}`), http.StatusConflict, "BucketExists")
	wantStatus(t, hs.do("POST", "/v1/buckets", `{"name":"Bad_Name","owner":"JKOWNER"}`), http.StatusBadRequest, "InvalidBucketName")
	wantStatus(t, hs.do("POST", "/v1/buckets", `{"name":"videos","owner":"JKNOBODY"}`), http.StatusNotFound, "KeyNotFound")
	wantStatus(t, hs.do("POST", "/v1/buckets", `{`), http.StatusBadRequest, "BadRequest")

	rec := hs.do("PUT", "/v1/buckets/photos/grants/JKREADER", `{"read":true}`)
	wantStatus(t, rec, http.StatusOK, "")
	if !hs.buckets.buckets["photos"].Allows("JKREADER", meta.PermRead) {
		t.Fatal("grant not applied")
	}
	wantStatus(t, hs.do("PUT", "/v1/buckets/photos/grants/JKREADER", `{}`), http.StatusBadRequest, "BadRequest")
	wantStatus(t, hs.do("PUT", "/v1/buckets/photos/grants/JKREADER", `[`), http.StatusBadRequest, "BadRequest")
	wantStatus(t, hs.do("PUT", "/v1/buckets/photos/grants/JKNOBODY", `{"read":true}`), http.StatusNotFound, "KeyNotFound")
	wantStatus(t, hs.do("PUT", "/v1/buckets/missing/grants/JKREADER", `{"write":true}`), http.StatusNotFound, "BucketNotFound")

	type bucketJSON struct {
		Name   string               `json:"name"`
		Grants map[string]grantJSON `json:"grants"`
	}
	list := decode[[]bucketJSON](t, hs.do("GET", "/v1/buckets", ""))
	if len(list) != 1 || list[0].Grants["JKREADER"] != (grantJSON{Read: true}) || list[0].Grants["JKOWNER"] != (grantJSON{true, true, true}) {
		t.Fatalf("buckets = %+v", list)
	}

	wantStatus(t, hs.do("DELETE", "/v1/buckets/photos/grants/JKREADER", ""), http.StatusNoContent, "")
	if _, ok := hs.buckets.buckets["photos"].Grants["JKREADER"]; ok {
		t.Fatal("grant not revoked")
	}
	wantStatus(t, hs.do("DELETE", "/v1/buckets/missing/grants/JKREADER", ""), http.StatusNotFound, "BucketNotFound")

	hs.buckets.listErr = errors.New("boom")
	wantStatus(t, hs.do("GET", "/v1/buckets", ""), http.StatusInternalServerError, "InternalError")
}

func TestMaintenance(t *testing.T) {
	hs := newHarness()

	gc := decode[maintenance.GCReport](t, hs.do("POST", "/v1/maintenance/gc?sweep=true", ""))
	if gc.Deleted != 3 || !hs.maint.sweep {
		t.Fatalf("gc = %+v, sweep %v", gc, hs.maint.sweep)
	}
	if s := decode[maintenance.ScrubReport](t, hs.do("POST", "/v1/maintenance/scrub", "")); s.Checked != 7 {
		t.Fatalf("scrub = %+v", s)
	}
	if s := decode[maintenance.SnapshotReport](t, hs.do("POST", "/v1/maintenance/snapshot", "")); s.Path == "" {
		t.Fatalf("snapshot = %+v", s)
	}

	hs.maint.err = errors.New("disk full")
	for _, p := range []string{"/v1/maintenance/gc", "/v1/maintenance/scrub", "/v1/maintenance/snapshot"} {
		wantStatus(t, hs.do("POST", p, ""), http.StatusInternalServerError, "InternalError")
	}
	if strings.Contains(hs.do("POST", "/v1/maintenance/gc", "").Body.String(), "disk full") {
		t.Fatal("internal error detail reached the client")
	}
}

func TestAuditLogRecordsEveryCall(t *testing.T) {
	hs := newHarness()
	hs.do("DELETE", "/v1/keys/JKOWNER", "")

	line := hs.logs.String()
	for _, want := range []string{"msg=admin", "method=DELETE", "path=/v1/keys/JKOWNER", "status=204"} {
		if !strings.Contains(line, want) {
			t.Errorf("audit line %q lacks %q", line, want)
		}
	}
	if strings.Contains(line, token) {
		t.Fatal("the admin token was logged")
	}
}

func TestNewHandler_Defaults(t *testing.T) {
	h := NewHandler(Options{TokenSHA256: HashToken(token), Maintenance: &fakeMaintenance{}})
	r := httptest.NewRequest("GET", "/v1/status", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status with default options = %d", rec.Code)
	}
}
