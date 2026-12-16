package s3api

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestError_IsMatchesOnCode(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		target error
		want   bool
	}{
		{"same error", ErrNoSuchKey, ErrNoSuchKey, true},
		{"custom message, same code", ErrNoSuchKey.WithMessage("photos/a.jpg is gone"), ErrNoSuchKey, true},
		{"wrapped", fmt.Errorf("get: %w", ErrNoSuchKey), ErrNoSuchKey, true},
		{"different code", ErrNoSuchKey, ErrNoSuchBucket, false},
		{"plain error target", ErrNoSuchKey, errors.New("NoSuchKey"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := errors.Is(tt.err, tt.target); got != tt.want {
				t.Fatalf("errors.Is = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestError_WithMessageLeavesOriginalUntouched(t *testing.T) {
	custom := ErrInvalidArgument.WithMessage("max-keys must be a number")

	if custom.Message != "max-keys must be a number" || custom.Code != "InvalidArgument" {
		t.Fatalf("unexpected copy %+v", custom)
	}
	if ErrInvalidArgument.Message != "Invalid argument." {
		t.Fatalf("WithMessage changed the shared value: %q", ErrInvalidArgument.Message)
	}
	if got := custom.Error(); got != "InvalidArgument: max-keys must be a number" {
		t.Fatalf("Error() = %q", got)
	}
}

func TestErrorCatalog_IsWellFormed(t *testing.T) {
	all := []Error{
		ErrAccessDenied, ErrBadDigest, ErrBucketAlreadyOwned, ErrBucketNotEmpty,
		ErrEntityTooLarge, ErrInternalError, ErrInvalidAccessKeyID, ErrInvalidArgument,
		ErrInvalidBucketName, ErrInvalidPart, ErrInvalidPartOrder, ErrInvalidRange,
		ErrInvalidRequest, ErrMalformedXML, ErrMethodNotAllowed, ErrMissingContentLength,
		ErrNoSuchBucket, ErrNoSuchKey, ErrNoSuchUpload, ErrNotImplemented,
		ErrPreconditionFailed, ErrRequestTimeTooSkewed, ErrSignatureDoesNotMatch, ErrSlowDown,
	}
	seen := map[string]bool{}
	for _, e := range all {
		if e.Code == "" || e.Message == "" || http.StatusText(e.StatusCode) == "" || e.StatusCode < 400 {
			t.Errorf("malformed error %+v", e)
		}
		if seen[e.Code] {
			t.Errorf("duplicate code %s", e.Code)
		}
		seen[e.Code] = true
	}
}

func requestWithID(method, target, id string) *http.Request {
	r := httptest.NewRequest(method, target, http.NoBody)
	return r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id))
}

func decodeError(t *testing.T, body string) errorResponse {
	t.Helper()
	if !strings.HasPrefix(body, xml.Header) {
		t.Fatalf("body does not start with the XML header: %q", body)
	}
	var got errorResponse
	if err := xml.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("body is not valid XML: %v (%q)", err, body)
	}
	return got
}

func TestWriteError_RendersS3ErrorXML(t *testing.T) {
	rec := httptest.NewRecorder()
	r := requestWithID("GET", "/photos/a.jpg", "ABC123")

	writeError(rec, r, ErrNoSuchKey)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/xml" {
		t.Fatalf("Content-Type = %q", ct)
	}
	got := decodeError(t, rec.Body.String())
	want := errorResponse{
		XMLName:   xml.Name{Local: "Error"},
		Code:      "NoSuchKey",
		Message:   ErrNoSuchKey.Message,
		Resource:  "/photos/a.jpg",
		RequestID: "ABC123",
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestWriteError_EscapesUntrustedResource(t *testing.T) {
	rec := httptest.NewRecorder()
	r := requestWithID("GET", "/photos/%3C%2FResource%3E%3Cx%3E", "ID")

	writeError(rec, r, ErrNoSuchKey)

	got := decodeError(t, rec.Body.String())
	if got.Resource != "/photos/</Resource><x>" {
		t.Fatalf("Resource = %q, want the raw key back after decoding", got.Resource)
	}
}

func TestWriteError_HidesInternalErrors(t *testing.T) {
	rec := httptest.NewRecorder()
	r := requestWithID("GET", "/photos/a.jpg", "ID")

	writeError(rec, r, errors.New("open /var/lib/jolang/meta.db: permission denied"))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "meta.db") {
		t.Fatalf("internal detail leaked to the client: %q", body)
	}
	if got := decodeError(t, body); got.Code != "InternalError" {
		t.Fatalf("Code = %q, want InternalError", got.Code)
	}
}

func TestWriteError_HeadHasNoBody(t *testing.T) {
	rec := httptest.NewRecorder()
	r := requestWithID("HEAD", "/photos/a.jpg", "ID")

	writeError(rec, r, ErrNoSuchKey)

	if rec.Code != http.StatusNotFound || rec.Body.Len() != 0 {
		t.Fatalf("got status %d with %d body bytes, want 404 and none", rec.Code, rec.Body.Len())
	}
}
