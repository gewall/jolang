package webui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

type fakeObject struct{ body, contentType string }

// fakeObjects is an in-memory object service for one bucket.
type fakeObjects struct {
	all      map[string]fakeObject
	readErr  error // returned halfway through a download
	err      error
	onDelete func()
}

func (f *fakeObjects) List(_ context.Context, in object.ListInput) (object.ListOutput, error) {
	var out object.ListOutput
	seen := map[string]bool{}
	for _, k := range slices.Sorted(maps.Keys(f.all)) {
		rest, ok := strings.CutPrefix(k, in.Prefix)
		if !ok || k <= in.After {
			continue
		}
		if len(out.Objects)+len(out.CommonPrefixes) == in.MaxKeys {
			out.IsTruncated = true
			break
		}
		if i := strings.Index(rest, "/"); in.Delimiter != "" && i >= 0 {
			if p := in.Prefix + rest[:i+1]; !seen[p] {
				seen[p] = true
				out.CommonPrefixes = append(out.CommonPrefixes, p)
			}
			continue
		}
		out.Objects = append(out.Objects, meta.Object{Key: k, Size: int64(len(f.all[k].body))})
		out.NextAfter = k
	}
	return out, f.err
}

func (f *fakeObjects) Head(_ context.Context, in object.GetInput) (object.GetOutput, error) {
	o, ok := f.all[in.Key]
	if !ok {
		return object.GetOutput{}, meta.ErrObjectNotFound
	}
	return object.GetOutput{Object: meta.Object{Key: in.Key, Size: int64(len(o.body))}}, nil
}

func (f *fakeObjects) Get(ctx context.Context, in object.GetInput) (object.GetOutput, error) {
	out, err := f.Head(ctx, in)
	if err != nil {
		return out, err
	}
	var r io.Reader = strings.NewReader(f.all[in.Key].body)
	if f.readErr != nil {
		r = io.MultiReader(io.LimitReader(r, 1), errReader{f.readErr})
	}
	out.Body = io.NopCloser(r)
	return out, nil
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func (f *fakeObjects) Put(_ context.Context, in object.PutInput) (meta.Object, error) {
	if err := object.ValidateKey(in.Key); err != nil {
		return meta.Object{}, err
	}
	if f.err != nil {
		return meta.Object{}, f.err
	}
	b, err := io.ReadAll(in.Body)
	if err != nil {
		return meta.Object{}, err
	}
	f.all[in.Key] = fakeObject{string(b), in.Headers.ContentType}
	return meta.Object{}, nil
}

func (f *fakeObjects) DeleteMany(_ context.Context, _ string, keys []string) ([]object.DeleteResult, error) {
	if f.onDelete != nil {
		f.onDelete()
	}
	out := make([]object.DeleteResult, len(keys))
	for i, k := range keys {
		out[i] = object.DeleteResult{Key: k, Err: f.err}
		delete(f.all, k)
	}
	return out, nil
}

func TestFiles_Browse(t *testing.T) {
	hs := newHarness(t).signIn()
	const p = "/ui/buckets/photos/files"
	hs.want(hs.do("GET", p, nil), 200, "This bucket is empty.", "Drop files or folders here")

	for _, k := range []string{"readme.txt", "2026/bali/<i>x&y.jpg", "2026/bali/", "2026/list.csv"} {
		hs.objects.all[k] = fakeObject{body: "12345"}
	}
	root := hs.do("GET", p, nil)
	hs.want(root, 200, "readme.txt", "5 B", `href="/ui/buckets/photos/files?prefix=2026%2F"`)
	// Links inside the delete form must not inherit its confirmation.
	if !strings.Contains(root.Body.String(), `<div class="scroll" hx-confirm="unset">`) {
		t.Error("opening a folder would ask to delete it")
	}
	if strings.Contains(root.Body.String(), "list.csv") {
		t.Fatal("the root lists files of a folder")
	}
	hs.want(hs.do("GET", p+"?prefix=2026/bali", nil), 200, "&lt;i&gt;x&amp;y.jpg", "(folder placeholder)",
		`<a href="/ui/buckets/photos/files">photos</a>`, `<a href="/ui/buckets/photos/files?prefix=2026%2F">2026</a>`, "<h1>bali</h1>",
		`download?key=2026%2Fbali%2F%3Ci%3Ex%26y.jpg`)
	hs.want(hs.do("GET", p+"?prefix=nope/", nil), 200, "This folder is empty.")
	hs.want(hs.do("GET", "/ui/buckets/missing/files", nil), 404, "bucket does not exist")

	hs.objects.err = errors.New("boom")
	hs.want(hs.do("GET", p, nil), 500)
}

func TestFiles_Pages(t *testing.T) {
	hs := newHarness(t).signIn()
	for i := range filesPerPage + 1 {
		hs.objects.all[fmt.Sprintf("f%04d", i)] = fakeObject{}
	}
	first := hs.do("GET", "/ui/buckets/photos/files", nil)
	hs.want(first, 200, "Next page", "after=f0199")
	last := hs.do("GET", "/ui/buckets/photos/files?after=f0199", nil)
	hs.want(last, 200, "f0200", "First page")
	if strings.Contains(last.Body.String(), "Next page") {
		t.Fatal("the last page links to another")
	}
}

func (hs *harness) put(path, body string, headers ...string) *httptest.ResponseRecorder {
	hs.t.Helper()
	r := httptest.NewRequestWithContext(hs.t.Context(), "PUT", path, strings.NewReader(body))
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

func TestUpload(t *testing.T) {
	hs := newHarness(t)
	const p = "/ui/buckets/photos/files?key="
	if rec := hs.put(p+"a", "x"); rec.Code != 401 || len(hs.objects.all) != 0 {
		t.Fatalf("signed out: %d", rec.Code)
	}
	hs.signIn()
	big := strings.Repeat("x", 2*maxFormSize) // the form limit must not apply
	if rec := hs.put(p+"2026%2Fa+b.jpg", big, "Content-Type", "image/jpeg"); rec.Code != 204 {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	if o := hs.objects.all["2026/a b.jpg"]; o.body != big || o.contentType != "image/jpeg" {
		t.Fatalf("stored %d bytes of %q", len(o.body), o.contentType)
	}
	if !strings.Contains(hs.logs.String(), `method=PUT path=/ui/buckets/photos/files status=204`) || !strings.Contains(hs.logs.String(), `target="2026/a b.jpg"`) {
		t.Fatalf("not audited: %s", hs.logs.String())
	}
	if hs.put(p+"b", "x", "Content-Type", strings.Repeat("a", maxTypeLen+1)); hs.objects.all["b"].contentType != "" {
		t.Fatal("absurd content type stored")
	}
	if rec := hs.put(p+"c", "x", "Sec-Fetch-Site", "cross-site"); rec.Code != 403 {
		t.Fatalf("cross-site upload: %d", rec.Code)
	}

	for _, tt := range []struct {
		path string
		err  error
		code int
		msg  string
	}{
		{p, nil, 400, "cannot be used"},
		{p + strings.Repeat("k", 1025), nil, 400, "too long"},
		{"/ui/buckets/missing/files?key=a", nil, 404, "bucket does not exist"},
		{p + "a", object.ErrEntityTooLarge, 413, "5 GiB"},
		{p + "a", object.ErrSizeMismatch, 400, "cut short"},
	} {
		hs.objects.err = tt.err
		rec := hs.put(tt.path, "x")
		hs.want(rec, tt.code, tt.msg)
		if strings.Contains(rec.Body.String(), "<") {
			t.Errorf("%s: the script expects plain text", tt.path)
		}
	}
}

func TestUpload_NeedsALength(t *testing.T) {
	hs := newHarness(t).signIn()
	r := httptest.NewRequestWithContext(t.Context(), "PUT", "/ui/buckets/photos/files?key=a", io.NopCloser(strings.NewReader("x")))
	r.ContentLength = -1
	r.AddCookie(hs.cookie)
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, r)
	hs.want(rec, http.StatusLengthRequired)
}

func TestDownload(t *testing.T) {
	hs := newHarness(t).signIn()
	hs.objects.all["docs/laporan é\".html"] = fakeObject{"<script>alert(1)</script>", "text/html"}
	p := "/ui/buckets/photos/download?" + url.Values{"key": {"docs/laporan é\".html"}}.Encode()
	rec := hs.do("GET", p, nil)
	hs.want(rec, 200, "<script>alert(1)</script>")
	h := rec.Header()
	if h.Get("Content-Type") != "application/octet-stream" || h.Get("Content-Length") != "25" ||
		h.Get("Content-Disposition") != "attachment; filename*=utf-8''laporan%20%C3%A9%22.html" {
		t.Fatalf("headers = %v", h)
	}
	if !strings.Contains(hs.logs.String(), "path=/ui/buckets/photos/download status=200") {
		t.Fatal("download not audited")
	}
	if rec := hs.do("HEAD", p, nil); rec.Code != 200 || rec.Body.Len() != 0 {
		t.Fatalf("HEAD: %d with %d bytes", rec.Code, rec.Body.Len())
	}
	hs.want(hs.do("GET", "/ui/buckets/photos/download?key=nope", nil), 404, "file does not exist")

	hs.objects.readErr = errors.New("corrupt block")
	defer func() {
		if r := recover(); r != http.ErrAbortHandler { //nolint:errorlint // panic value, compared as net/http does
			t.Fatalf("a failed read must abort the connection, got %v", r)
		}
	}()
	hs.do("GET", p, nil)
}

func TestAttachment_FallsBack(t *testing.T) {
	if got := attachment("a/b.txt"); got != `attachment; filename=b.txt` {
		t.Fatalf("got %q", got)
	}
}

func TestDeleteFiles(t *testing.T) {
	hs := newHarness(t).signIn()
	const p = "/ui/buckets/photos/files/delete"
	fill := func() {
		hs.objects.all = map[string]fakeObject{"a": {}, "b": {}, "c": {}, "d/1": {}, "d/e/2": {}, "dd": {}}
	}
	fill()
	rec := hs.do("POST", p, url.Values{"file": {"a", "b"}, "folder": {"d/"}, "prefix": {"x/"}})
	if rec.Code != 303 || rec.Header().Get("Location") != "/ui/buckets/photos/files?prefix=x%2F" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	if left := slices.Sorted(maps.Keys(hs.objects.all)); !slices.Equal(left, []string{"c", "dd"}) {
		t.Fatalf("left %v", left)
	}
	hs.want(hs.do("GET", "/ui/buckets/photos/files", nil), 200, "4 files deleted.")

	hs.want(hs.do("POST", p, nil), 400, "Nothing was selected")
	hs.want(hs.do("POST", p, url.Values{"folder": {"d"}}), 400, "not a folder")
	hs.want(hs.do("POST", p, url.Values{"folder": {""}}), 400, "not a folder")
	hs.want(hs.do("POST", "/ui/buckets/missing/files/delete", url.Values{"file": {"c"}}), 404)
	hs.want(hs.do("POST", p, url.Values{"file": {strings.Repeat("a", maxFormSize)}}), 400, "Select fewer")
	if len(hs.objects.all) != 2 {
		t.Fatal("a rejected request deleted something")
	}

	// A folder too large for one request is deleted in part, and says so.
	for i := range 2*object.MaxDeleteKeys + 1 {
		hs.objects.all[fmt.Sprintf("big/%05d", i)] = fakeObject{}
	}
	hs.objects.onDelete = func() { hs.now = hs.now.Add(deleteBudget + time.Second) }
	hs.do("POST", p, url.Values{"folder": {"big/"}})
	hs.want(hs.do("GET", "/ui/buckets/photos/files", nil), 200, "Deleted 1000 files so far")

	hs.objects.onDelete, hs.objects.err = nil, errors.New("disk")
	hs.want(hs.do("POST", p, url.Values{"file": {"c"}}), 500)
	hs.want(hs.do("POST", p, url.Values{"folder": {"big/"}}), 500)
}
