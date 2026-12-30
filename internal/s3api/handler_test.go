package s3api

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/auth"
	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

// fixedClock advances by step on every call, so durations are predictable.
func fixedClock(step time.Duration) func() time.Time {
	t := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	return func() time.Time {
		t = t.Add(step)
		return t
	}
}

func testOptions(logs *bytes.Buffer) Options {
	return Options{
		Logger:       slog.New(slog.NewTextHandler(logs, nil)),
		NewRequestID: func() string { return "REQ1" },
		Now:          fixedClock(25 * time.Millisecond),
	}
}

func serve(h http.Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, http.NoBody))
	return rec
}

// testAPI builds an api whose requests authenticate as the owner.
func testAPI(ops map[Operation]opFunc) *api {
	return &api{
		ops:    ops,
		auth:   &fakeAuth{id: auth.Identity{AccessKeyID: "JKOWNER", PayloadHash: auth.UnsignedPayload}},
		logger: slog.New(slog.DiscardHandler),
	}
}

func TestNewHandler_WithoutServicesEverythingIsNotImplemented(t *testing.T) {
	var logs bytes.Buffer
	h := NewHandler(testOptions(&logs))

	rec := serve(h, "GET", "/")

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", rec.Code)
	}
	if got := rec.Header().Get("X-Amz-Request-Id"); got != "REQ1" {
		t.Fatalf("X-Amz-Request-Id = %q, want REQ1", got)
	}
	if got := rec.Header().Get("Server"); got != "jolang" {
		t.Fatalf("Server = %q, want jolang", got)
	}
	body := decodeError(t, rec.Body.String())
	if body.Code != "NotImplemented" || body.RequestID != "REQ1" {
		t.Fatalf("unexpected body %+v", body)
	}
}

func TestNewHandler_ZeroOptionsWork(t *testing.T) {
	rec := serve(NewHandler(Options{}), "GET", "/")

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", rec.Code)
	}
	if id := rec.Header().Get("X-Amz-Request-Id"); !regexp.MustCompile(`^[0-9A-F]{16}$`).MatchString(id) {
		t.Fatalf("request ID %q is not 16 upper-case hex characters", id)
	}
}

func TestNewHandler_UnknownOperationIsRefusedBeforeAuth(t *testing.T) {
	hs := newHarness()
	hs.auth.err = auth.ErrMissing

	rec := hs.do("GET", "/photos/a.jpg?acl", "")

	wantError(t, rec, http.StatusNotImplemented, "NotImplemented")
}

func TestAPI_DispatchesToRegisteredOperation(t *testing.T) {
	var got *call
	a := testAPI(map[Operation]opFunc{
		OpGetObject: func(c *call) error {
			got = c
			_, err := io.WriteString(c.w, "content")
			return err
		},
	})
	var logs bytes.Buffer

	rec := serve(wrap(a, testOptions(&logs)), "GET", "/photos/a.jpg")

	if rec.Code != http.StatusOK || rec.Body.String() != "content" {
		t.Fatalf("got %d %q, want 200 \"content\"", rec.Code, rec.Body.String())
	}
	if want := (Route{OpGetObject, "photos", "a.jpg"}); got.route != want {
		t.Fatalf("route = %+v, want %+v", got.route, want)
	}
	if got.caller.AccessKeyID != "JKOWNER" {
		t.Fatalf("caller = %+v, want the authenticated key", got.caller)
	}
}

func TestAPI_AuthenticationFailures(t *testing.T) {
	tests := []struct {
		err    error
		status int
		code   string
	}{
		{auth.ErrMissing, http.StatusForbidden, "AccessDenied"},
		{auth.ErrSignatureMismatch, http.StatusForbidden, "SignatureDoesNotMatch"},
		{auth.ErrUnknownKey, http.StatusForbidden, "InvalidAccessKeyId"},
		{auth.ErrTimeSkewed, http.StatusForbidden, "RequestTimeTooSkewed"},
		{auth.ErrExpired, http.StatusForbidden, "AccessDenied"},
		{auth.ErrMalformed, http.StatusBadRequest, "AuthorizationHeaderMalformed"},
		{auth.ErrUnsupported, http.StatusNotImplemented, "NotImplemented"},
	}
	for _, tt := range tests {
		t.Run(tt.code+"/"+tt.err.Error(), func(t *testing.T) {
			hs := newHarness()
			hs.auth.err = tt.err

			wantError(t, hs.do("GET", "/", ""), tt.status, tt.code)
		})
	}
}

func TestAPI_MalformedAuthExplainsWhy(t *testing.T) {
	hs := newHarness()
	hs.auth.err = errors.Join(auth.ErrMalformed, errors.New(`region "us-east-1" is wrong; expecting "jolang"`))

	rec := hs.do("GET", "/", "")

	if body := decodeError(t, rec.Body.String()); !strings.Contains(body.Message, "expecting") {
		t.Fatalf("message %q does not explain the problem", body.Message)
	}
}

func TestAPI_InternalErrorsAreLoggedNotShown(t *testing.T) {
	hs := newHarness()
	hs.buckets.listErr = errors.New("bbolt: database not open")

	rec := hs.do("GET", "/", "")

	wantError(t, rec, http.StatusInternalServerError, "InternalError")
	if strings.Contains(rec.Body.String(), "bbolt") {
		t.Fatal("internal detail reached the client")
	}
	if !strings.Contains(hs.logs.String(), "bbolt: database not open") {
		t.Fatalf("internal error not logged: %q", hs.logs.String())
	}
}

func TestAPI_SignedPayloadIsVerified(t *testing.T) {
	hs := newHarness()
	hs.auth.id.PayloadHash = strings.Repeat("0", 64) // not the hash of the body
	hs.objects.put = func(in object.PutInput) (meta.Object, error) {
		return meta.Object{}, readAllBody(in.Body)
	}

	rec := hs.do("PUT", "/photos/a.txt", "tampered")

	wantError(t, rec, http.StatusBadRequest, "XAmzContentSHA256Mismatch")
}

func TestAccessLog_RecordsRequestWithoutSecrets(t *testing.T) {
	var logs bytes.Buffer
	h := NewHandler(testOptions(&logs))
	r := httptest.NewRequest("GET", "/photos/a.jpg?X-Amz-Signature=deadbeef&X-Amz-Credential=AKID", http.NoBody)
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKID/..., Signature=cafebabe")

	h.ServeHTTP(httptest.NewRecorder(), r)

	line := logs.String()
	for _, want := range []string{"request_id=REQ1", "method=GET", "path=/photos/a.jpg", "op=GetObject", "status=501", "duration=25ms"} {
		if !strings.Contains(line, want) {
			t.Errorf("access log %q lacks %q", line, want)
		}
	}
	for _, secret := range []string{"deadbeef", "cafebabe", "AKID"} {
		if strings.Contains(line, secret) {
			t.Errorf("access log leaked %q: %q", secret, line)
		}
	}
}

func TestAccessLog_DefaultsToOKWhenNothingIsWritten(t *testing.T) {
	a := testAPI(map[Operation]opFunc{OpDeleteObject: func(*call) error { return nil }})
	var logs bytes.Buffer

	serve(wrap(a, testOptions(&logs)), "DELETE", "/photos/a.jpg")

	if !strings.Contains(logs.String(), "status=200") {
		t.Fatalf("access log %q lacks status=200", logs.String())
	}
}

func TestRecover_PanicBecomesInternalError(t *testing.T) {
	a := testAPI(map[Operation]opFunc{OpGetObject: func(*call) error { panic("index out of range") }})
	var logs bytes.Buffer

	rec := serve(wrap(a, testOptions(&logs)), "GET", "/photos/a.jpg")

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if body := decodeError(t, rec.Body.String()); body.Code != "InternalError" {
		t.Fatalf("Code = %q, want InternalError", body.Code)
	}
	if strings.Contains(rec.Body.String(), "index out of range") {
		t.Fatal("panic value leaked to the client")
	}
	if !strings.Contains(logs.String(), "panic while serving request") || !strings.Contains(logs.String(), "status=500") {
		t.Fatalf("panic or access log missing: %q", logs.String())
	}
}

func TestRecover_PanicAfterHeadersKeepsResponse(t *testing.T) {
	a := testAPI(map[Operation]opFunc{
		OpGetObject: func(c *call) error {
			c.w.WriteHeader(http.StatusOK)
			panic("disk read failed mid-stream")
		},
	})
	var logs bytes.Buffer

	rec := serve(wrap(a, testOptions(&logs)), "GET", "/photos/a.jpg")

	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("got %d with body %q, want the original 200 left alone", rec.Code, rec.Body.String())
	}
}

func TestRecover_ErrAbortHandlerPropagates(t *testing.T) {
	a := testAPI(map[Operation]opFunc{OpGetObject: func(*call) error { panic(http.ErrAbortHandler) }})
	var logs bytes.Buffer
	h := wrap(a, testOptions(&logs))

	defer func() {
		rec := recover()
		err, ok := rec.(error)
		if !ok || !errors.Is(err, http.ErrAbortHandler) {
			t.Fatalf("recovered %v, want http.ErrAbortHandler", rec)
		}
	}()
	serve(h, "GET", "/photos/a.jpg")
	t.Fatal("ServeHTTP returned, want the ErrAbortHandler panic to propagate")
}

func TestStatusWriter_CountsBytesAndUnwraps(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: rec}

	_, _ = sw.Write([]byte("hello"))
	sw.WriteHeader(http.StatusTeapot) // too late: the first status wins.

	if sw.status != http.StatusOK || sw.bytes != 5 {
		t.Fatalf("status=%d bytes=%d, want 200 and 5", sw.status, sw.bytes)
	}
	if sw.Unwrap() != rec {
		t.Fatal("Unwrap did not return the underlying writer")
	}
}

func TestNewRequestID_IsUnique(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		id := newRequestID()
		if seen[id] {
			t.Fatalf("duplicate request ID %s", id)
		}
		seen[id] = true
	}
}

func TestToS3Error_CoversEveryDomainError(t *testing.T) {
	for _, m := range errorMap {
		got, known := toS3Error(m.domain)
		if !known || got.Code != m.s3.Code {
			t.Errorf("toS3Error(%v) = (%s, %v), want %s", m.domain, got.Code, known, m.s3.Code)
		}
	}
	if got, known := toS3Error(errors.New("unexpected")); known || got.Code != "InternalError" {
		t.Errorf("unknown error = (%s, %v), want (InternalError, false)", got.Code, known)
	}
	if got, _ := toS3Error(bucket.ErrInvalidName); got.Message == ErrInvalidBucketName.Message {
		t.Error("detail errors should carry the domain message")
	}
}

func TestSandboxObjects(t *testing.T) {
	for _, on := range []bool{true, false} {
		rec := serve(NewHandler(Options{SandboxObjects: on}), "GET", "/bucket/page.html")
		if got := rec.Header().Get("Content-Security-Policy") == "sandbox"; got != on {
			t.Errorf("SandboxObjects=%v: sandboxed=%v", on, got)
		}
	}
}
