package webui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/block"
	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/keys"
	"github.com/gewall/jolang/internal/maintenance"
	"github.com/gewall/jolang/internal/meta"
)

const token = "admin-token-for-tests"

type fakeKeys struct {
	all []meta.AccessKey
	err error
}

func (f *fakeKeys) Create(_ context.Context, name string, can bool) (keys.Credentials, error) {
	if name == "" {
		return keys.Credentials{}, keys.ErrInvalidName
	}
	f.all = append(f.all, meta.AccessKey{ID: "JKNEW", Name: name, CanCreateBucket: can})
	return keys.Credentials{AccessKeyID: "JKNEW", SecretAccessKey: "s3cr3t-value"}, nil
}

func (f *fakeKeys) Get(_ context.Context, id string) (meta.AccessKey, error) {
	for _, k := range f.all {
		if k.ID == id {
			return k, nil
		}
	}
	return meta.AccessKey{}, meta.ErrKeyNotFound
}

func (f *fakeKeys) List(context.Context) ([]meta.AccessKey, error) { return f.all, f.err }

func (f *fakeKeys) Delete(_ context.Context, id string) error {
	f.all = slices.DeleteFunc(f.all, func(k meta.AccessKey) bool { return k.ID == id })
	return nil
}

type fakeBuckets struct {
	all map[string]meta.Bucket
	err error
}

func (f *fakeBuckets) Create(_ context.Context, c bucket.Caller, name string) error {
	if err := bucket.ValidateName(name); err != nil {
		return err
	}
	f.all[name] = meta.Bucket{Name: name, Grants: map[string]meta.Permission{c.AccessKeyID: meta.PermAll}}
	return nil
}

func (f *fakeBuckets) Remove(_ context.Context, name string) error {
	if name == "full" {
		return meta.ErrBucketNotEmpty
	}
	delete(f.all, name)
	return nil
}

func (f *fakeBuckets) ListAll(context.Context) ([]meta.Bucket, error) {
	var out []meta.Bucket
	for _, b := range f.all {
		out = append(out, b)
	}
	return out, f.err
}

func (f *fakeBuckets) Grant(_ context.Context, name, id string, p meta.Permission) error {
	b, ok := f.all[name]
	if !ok {
		return meta.ErrBucketNotFound
	}
	b.Grants[id] = p
	return nil
}

type fakeMaint struct {
	status    maintenance.Status
	triggered []string
	err       error
}

func (f *fakeMaint) Trigger(job string) error {
	f.triggered = append(f.triggered, job)
	return f.err
}
func (f *fakeMaint) Status() maintenance.Status { return f.status }

type harness struct {
	t       *testing.T
	h       http.Handler
	keys    *fakeKeys
	buckets *fakeBuckets
	objects *fakeObjects
	maint   *fakeMaint
	counts  Counts
	logs    bytes.Buffer
	now     time.Time
	cookie  *http.Cookie
}

func newHarness(t *testing.T) *harness {
	sum := sha256.Sum256([]byte(token))
	hs := &harness{t: t, now: time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC), maint: &fakeMaint{}, objects: &fakeObjects{all: map[string]fakeObject{}},
		keys: &fakeKeys{all: []meta.AccessKey{{ID: "JK1", Name: "laptop"}, {ID: "JK2", Name: "<b>evil</b>"}}},
		buckets: &fakeBuckets{all: map[string]meta.Bucket{
			"photos": {Name: "photos", Grants: map[string]meta.Permission{"JK1": meta.PermRead}},
			"full":   {Name: "full", Grants: map[string]meta.Permission{}},
		}}}
	hs.h = NewHandler(Options{
		TokenSHA256: hex.EncodeToString(sum[:]), Keys: hs.keys, Buckets: hs.buckets, Objects: hs.objects, Maintenance: hs.maint,
		Counts: func(context.Context) (Counts, error) { return hs.counts, hs.keys.err },
		S3URL:  "https://s3.example.com", Region: "jolang", Version: "test",
		Logger: slog.New(slog.NewTextHandler(&hs.logs, nil)), Now: func() time.Time { return hs.now },
	})
	return hs
}

func (hs *harness) do(method, path string, form url.Values, headers ...string) *httptest.ResponseRecorder {
	hs.t.Helper()
	r := httptest.NewRequestWithContext(hs.t.Context(), method, path, strings.NewReader(form.Encode()))
	if method == "POST" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	if hs.cookie != nil {
		r.AddCookie(hs.cookie)
	}
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, r)
	return rec
}

func (hs *harness) signIn(headers ...string) *harness {
	hs.t.Helper()
	rec := hs.do("POST", "/ui/login", url.Values{"token": {" " + token + "\n"}}, headers...)
	if rec.Code != http.StatusSeeOther || len(rec.Result().Cookies()) != 1 {
		hs.t.Fatalf("sign in: %d", rec.Code)
	}
	hs.cookie = rec.Result().Cookies()[0]
	return hs
}

func (hs *harness) want(rec *httptest.ResponseRecorder, status int, texts ...string) {
	hs.t.Helper()
	if rec.Code != status {
		hs.t.Fatalf("status = %d, want %d", rec.Code, status)
	}
	for _, s := range texts {
		if !strings.Contains(rec.Body.String(), s) {
			hs.t.Errorf("page lacks %q", s)
		}
	}
}

func TestEverythingNeedsASession(t *testing.T) {
	hs := newHarness(t)
	for _, req := range [][2]string{
		{"GET", "/ui/"}, {"GET", "/ui/buckets"}, {"GET", "/ui/buckets/photos"}, {"GET", "/ui/keys"},
		{"GET", "/ui/maintenance"}, {"GET", "/ui/status"}, {"GET", "/ui/nope"}, {"POST", "/ui/logout"},
		{"POST", "/ui/keys"}, {"POST", "/ui/keys/JK1/delete"}, {"POST", "/ui/buckets"},
		{"POST", "/ui/buckets/photos/delete"}, {"POST", "/ui/buckets/photos/grants"}, {"POST", "/ui/maintenance/gc"},
		{"GET", "/ui/buckets/photos/files"}, {"GET", "/ui/buckets/photos/download?key=a"}, {"POST", "/ui/buckets/photos/files/delete"},
	} {
		for _, c := range []*http.Cookie{nil, {Name: cookieName, Value: "forged"}} {
			hs.cookie = c
			if rec := hs.do(req[0], req[1], nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/ui/login" {
				t.Errorf("%v: %d %q, want a redirect to sign in", req, rec.Code, rec.Header().Get("Location"))
			}
		}
	}
	if len(hs.keys.all) != 2 || len(hs.buckets.all) != 2 || len(hs.maint.triggered) != 0 {
		t.Fatal("an unauthenticated request changed something")
	}
	rec := hs.do("GET", "/ui/status", nil, "HX-Request", "true")
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("HX-Redirect") != "/ui/login" {
		t.Fatalf("background request: %d %v", rec.Code, rec.Header())
	}
}

func TestLogin(t *testing.T) {
	hs := newHarness(t)
	hs.want(hs.do("GET", "/ui/login", nil), 200, "Admin token")
	rec := hs.do("POST", "/ui/login", url.Values{"token": {"wrong"}})
	hs.want(rec, 401, "not valid")
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("a wrong token got a cookie")
	}

	hs.signIn("X-Forwarded-Proto", "https")
	if c := hs.cookie; !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/ui/" {
		t.Fatalf("cookie = %+v", c)
	}
	if rec := hs.do("GET", "/ui/login", nil); rec.Code != 303 {
		t.Fatalf("login page while signed in: %d", rec.Code)
	}
	if hs.do("POST", "/ui/logout", nil).Code != 303 || hs.do("GET", "/ui/", nil).Code != 303 {
		t.Fatal("session alive after signing out")
	}
	if strings.Contains(hs.logs.String(), token) || !strings.Contains(hs.logs.String(), `msg="web ui" method=POST path=/ui/login status=401`) {
		t.Fatalf("audit log: %s", hs.logs.String())
	}
}

func TestLogin_DisabledWithoutTokenHash(t *testing.T) {
	h := NewHandler(Options{})
	r := httptest.NewRequestWithContext(t.Context(), "POST", "/ui/login", strings.NewReader("token="))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != 401 {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestLogin_BlocksAfterRepeatedFailuresPerClient(t *testing.T) {
	hs := newHarness(t)
	from := func(ip, tok string) int {
		r := httptest.NewRequestWithContext(t.Context(), "POST", "/ui/login", strings.NewReader("token="+tok))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.RemoteAddr = "172.18.0.1:1234"
		r.Header.Set("X-Forwarded-For", "6.6.6.6, "+ip)
		rec := httptest.NewRecorder()
		hs.h.ServeHTTP(rec, r)
		return rec.Code
	}
	for range maxFailures {
		if got := from("203.0.113.5", "wrong"); got != 401 {
			t.Fatalf("got %d, want 401", got)
		}
	}
	if got := from("203.0.113.5", token); got != 429 {
		t.Fatalf("blocked client got %d, want 429", got)
	}
	if got := from("203.0.113.6", token); got != 303 {
		t.Fatalf("another client got %d, want 303", got)
	}
	hs.now = hs.now.Add(failureWindow)
	if got := from("203.0.113.5", token); got != 303 {
		t.Fatalf("after the window got %d, want 303", got)
	}
}

func TestLoginLimiter_BoundsMemory(t *testing.T) {
	now := time.Now()
	l := newLoginLimiter(func() time.Time { return now })
	for i := range maxClients + 5 {
		l.fail(fmt.Sprint(i))
	}
	if len(l.m) > maxClients {
		t.Fatalf("%d clients kept", len(l.m))
	}
}

func TestClientAddr(t *testing.T) {
	for _, tt := range []struct{ remote, xff, want string }{
		{"198.51.100.7:1", "", "198.51.100.7"},
		{"198.51.100.7:1", "1.2.3.4", "198.51.100.7"}, // not a proxy: header ignored
		{"127.0.0.1:1", "9.9.9.9, 1.2.3.4", "1.2.3.4"},
		{"127.0.0.1:1", "junk", "127.0.0.1"},
		{"[2001:db8:1:2:3::4]:1", "", "2001:db8:1:2::/64"},
		{"pipe", "", "pipe"},
	} {
		r := httptest.NewRequestWithContext(t.Context(), "GET", "/", nil)
		r.RemoteAddr = tt.remote
		if tt.xff != "" {
			r.Header.Set("X-Forwarded-For", tt.xff)
		}
		if got := clientAddr(r); got != tt.want {
			t.Errorf("clientAddr(%q, %q) = %q, want %q", tt.remote, tt.xff, got, tt.want)
		}
	}
}

func TestSession_Expires(t *testing.T) {
	hs := newHarness(t).signIn()
	hs.now = hs.now.Add(50 * time.Minute)
	hs.want(hs.do("GET", "/ui/", nil), 200)
	hs.now = hs.now.Add(50 * time.Minute)
	hs.want(hs.do("GET", "/ui/status", nil), 200) // polling does not extend it
	hs.now = hs.now.Add(11 * time.Minute)
	if hs.do("GET", "/ui/", nil).Code != 303 {
		t.Fatal("idle session still works")
	}

	hs.signIn()
	for range 14 {
		hs.now = hs.now.Add(55 * time.Minute)
		hs.do("GET", "/ui/", nil)
	}
	if hs.do("GET", "/ui/", nil).Code != 303 {
		t.Fatal("session outlived its maximum age")
	}
}

func TestSessions_DropTheOldestWhenFull(t *testing.T) {
	now := time.Now()
	s := newSessions(func() time.Time { return now })
	first := s.create()
	var last string
	for range maxSessions {
		now = now.Add(time.Second)
		last = s.create()
	}
	if s.touch(first, true) || !s.touch(last, true) || len(s.m) != maxSessions {
		t.Fatalf("%d sessions, first alive %v", len(s.m), s.touch(first, true))
	}
	if s.takeFlash(first) != "" {
		t.Fatal("flash of a dead session")
	}
}

func TestCrossOriginPostIsRejected(t *testing.T) {
	hs := newHarness(t).signIn()
	for _, h := range [][]string{{"Sec-Fetch-Site", "cross-site"}, {"Sec-Fetch-Site", "same-site"}, {"Origin", "null"}} {
		if rec := hs.do("POST", "/ui/keys/JK1/delete", nil, h...); rec.Code != 403 {
			t.Errorf("%v: %d, want 403", h, rec.Code)
		}
	}
	if len(hs.keys.all) != 2 {
		t.Fatal("key deleted by another site")
	}
}

func TestSecurityHeaders(t *testing.T) {
	hs := newHarness(t).signIn()
	a, b := hs.do("GET", "/ui/", nil), hs.do("GET", "/ui/", nil)
	csp := a.Header().Get("Content-Security-Policy")
	nonce := regexp.MustCompile(`script-src 'nonce-(\w+)'`).FindStringSubmatch(csp)
	if nonce == nil || !strings.Contains(a.Body.String(), `nonce="`+nonce[1]+`"`) || strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("CSP = %q", csp)
	}
	if csp == b.Header().Get("Content-Security-Policy") {
		t.Fatal("nonce reused")
	}
	if a.Header().Get("Cache-Control") != "no-store" || a.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers = %v", a.Header())
	}
	if hs.do("GET", "/ui/", nil, "X-Forwarded-Proto", "https").Header().Get("Strict-Transport-Security") == "" {
		t.Fatal("no HSTS over HTTPS")
	}
}

func TestAssets(t *testing.T) {
	hs := newHarness(t)
	rec := hs.do("GET", "/ui/assets/htmx.min.js?v="+hashAssets(), nil)
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	if rec := hs.do("GET", "/ui/assets/style.css", nil); rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unversioned: %d %v", rec.Code, rec.Header())
	}
	if hs.do("GET", "/ui/assets/", nil).Code != 404 {
		t.Fatal("directory listed")
	}
	if rec := hs.do("GET", "/", nil); rec.Header().Get("Location") != "/ui/" {
		t.Fatalf("/ goes to %q", rec.Header().Get("Location"))
	}
}

func TestOverview(t *testing.T) {
	hs := newHarness(t).signIn()
	hs.want(hs.do("GET", "/ui/", nil), 200, "Data not checked yet", "Create an access key")
	hs.counts = Counts{Keys: 1}
	hs.want(hs.do("GET", "/ui/", nil), 200, "Create your first bucket")
	hs.maint.status.LastScrub = &maintenance.ScrubReport{Checked: 3}
	hs.want(hs.do("GET", "/ui/", nil), 200, "All data is intact")
	at := hs.now
	hs.maint.status = maintenance.Status{
		LastScrub: &maintenance.ScrubReport{Corrupt: make([]block.Hash, 1), Missing: make([]block.Hash, 1)},
		LastError: "disk full", LastErrorJob: "snapshot", LastErrorAt: &at,
	}
	hs.want(hs.do("GET", "/ui/", nil), 200, "2 blocks are damaged", "The last snapshot job failed on 30 Dec 2026", "disk full")
}

func TestBuckets(t *testing.T) {
	hs := newHarness(t).signIn()
	hs.want(hs.do("GET", "/ui/buckets", nil), 200, "photos", "laptop", "No one")

	rec := hs.do("POST", "/ui/buckets", url.Values{"name": {"music"}, "owner": {"JK1"}})
	if rec.Code != 303 || rec.Header().Get("Location") != "/ui/buckets/music" || !hs.buckets.all["music"].Allows("JK1", meta.PermAll) {
		t.Fatalf("create: %d %v", rec.Code, hs.buckets.all["music"])
	}
	hs.want(hs.do("GET", "/ui/buckets/music", nil), 200, "Bucket created.", "&lt;b&gt;evil&lt;/b&gt;")
	if strings.Contains(hs.do("GET", "/ui/buckets/music", nil).Body.String(), "Bucket created.") {
		t.Fatal("notice shown twice")
	}
	hs.want(hs.do("POST", "/ui/buckets", url.Values{"name": {"Bad_Name"}, "owner": {"JK1"}}), 400, "lowercase", `href="/ui/buckets"`)
	hs.want(hs.do("POST", "/ui/buckets", url.Values{"name": {"music2"}, "owner": {"NOPE"}}), 404, "access key does not exist")
	hs.want(hs.do("GET", "/ui/buckets/missing", nil), 404, "bucket does not exist")

	grant := url.Values{"key": {"JK2"}, "read": {"1"}, "write": {"1"}}
	if hs.do("POST", "/ui/buckets/photos/grants", grant).Code != 303 || hs.buckets.all["photos"].Grants["JK2"] != meta.PermRead|meta.PermWrite {
		t.Fatalf("grants = %v", hs.buckets.all["photos"].Grants)
	}
	hs.do("POST", "/ui/buckets/photos/grants", url.Values{"key": {"JK1"}})
	if hs.buckets.all["photos"].Grants["JK1"] != 0 {
		t.Fatal("access not revoked")
	}
	hs.want(hs.do("GET", "/ui/buckets/photos", nil), 200, "laptop no longer has access.")
	hs.want(hs.do("POST", "/ui/buckets/photos/grants", url.Values{"key": {"NOPE"}}), 404)
	hs.want(hs.do("POST", "/ui/buckets/missing/grants", grant), 404)

	hs.want(hs.do("POST", "/ui/buckets/full/delete", nil), 409, "Empty it first")
	if hs.do("POST", "/ui/buckets/photos/delete", nil).Code != 303 {
		t.Fatal("delete failed")
	}
	if _, ok := hs.buckets.all["photos"]; ok {
		t.Fatal("bucket still there")
	}
}

func TestKeys(t *testing.T) {
	hs := newHarness(t).signIn()
	hs.want(hs.do("GET", "/ui/keys", nil), 200, "JK1", "loses access to 1 bucket")

	hs.want(hs.do("POST", "/ui/keys", url.Values{"name": {"phone"}, "create_bucket": {"1"}}), 200,
		"s3cr3t-value", "endpoint_url = https://s3.example.com", "region = jolang")
	if k := hs.keys.all[2]; k.Name != "phone" || !k.CanCreateBucket {
		t.Fatalf("created %+v", k)
	}
	if strings.Contains(hs.do("GET", "/ui/keys", nil).Body.String()+hs.logs.String(), "s3cr3t-value") {
		t.Fatal("the secret appeared again")
	}
	hs.want(hs.do("POST", "/ui/keys", url.Values{"name": {""}}), 400, "cannot be used")

	if hs.do("POST", "/ui/keys/JK1/delete", nil).Code != 303 || len(hs.keys.all) != 2 {
		t.Fatal("key not deleted")
	}
	hs.want(hs.do("POST", "/ui/keys/JK1/delete", nil), 404)
	if !strings.Contains(hs.logs.String(), "path=/ui/keys/JK1/delete status=303") {
		t.Fatal("deletion not audited")
	}
}

func TestMaintenance(t *testing.T) {
	hs := newHarness(t).signIn()
	hs.want(hs.do("GET", "/ui/maintenance", nil), 200, "Not run since the server started")
	if hs.do("POST", "/ui/maintenance/scrub", nil).Code != 303 || !slices.Equal(hs.maint.triggered, []string{"scrub"}) {
		t.Fatalf("triggered %v", hs.maint.triggered)
	}
	hs.maint.err = maintenance.ErrBusy
	hs.want(hs.do("POST", "/ui/maintenance/sweep", nil), 409, "still running")

	hs.maint.status = maintenance.Status{Running: "scrub"}
	rec := hs.do("GET", "/ui/status", nil)
	hs.want(rec, 200, "Running: scrub", `hx-trigger="every 2s"`, "disabled")
	if strings.Contains(rec.Body.String(), "<html") {
		t.Fatal("status is a full page")
	}
	hs.maint.status = maintenance.Status{
		LastGC:       &maintenance.GCReport{Deleted: 2, FreedBytes: 3 << 20, Kept: 1},
		LastScrub:    &maintenance.ScrubReport{Checked: 5, Bytes: 100, Missing: make([]block.Hash, 1)},
		LastSnapshot: &maintenance.SnapshotReport{Path: "/data/snapshots/meta-1.db", Bytes: 5 << 30},
	}
	rec = hs.do("GET", "/ui/status", nil)
	hs.want(rec, 200, "Removed 2 blocks and freed 3.0 MiB", "1 block is", "1 missing out of 5 blocks", "meta-1.db", "5.0 GiB")
	if strings.Contains(rec.Body.String(), "hx-trigger") {
		t.Fatal("still polling although nothing runs")
	}
}

func TestInternalErrorsAreNotShown(t *testing.T) {
	hs := newHarness(t).signIn()
	hs.keys.err = errors.New("open /secret/path: broken")
	for _, p := range []string{"/ui/", "/ui/buckets", "/ui/buckets/photos", "/ui/keys"} {
		rec := hs.do("GET", p, nil)
		hs.want(rec, 500, "Something failed on the server")
		if strings.Contains(rec.Body.String(), "/secret/path") {
			t.Fatalf("%s leaks the error", p)
		}
	}
	if !strings.Contains(hs.logs.String(), "/secret/path") {
		t.Fatal("error not logged")
	}
	hs.keys.err, hs.buckets.err = nil, errors.New("x")
	hs.want(hs.do("GET", "/ui/keys", nil), 500)
	hs.want(hs.do("GET", "/ui/nope", nil), 404, "no such page")
}

func TestOversizedFormIsRejected(t *testing.T) {
	hs := newHarness(t).signIn()
	rec := hs.do("POST", "/ui/keys", url.Values{"name": {strings.Repeat("a", maxFormSize+1)}})
	if rec.Code == 200 || len(hs.keys.all) != 2 {
		t.Fatalf("oversized form accepted: %d", rec.Code)
	}
}
