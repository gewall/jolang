package s3api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

// FuzzResolve routes arbitrary paths, queries and hosts. The resolved bucket
// and key must come from the request, and nothing may panic.
func FuzzResolve(f *testing.F) {
	f.Add("GET", "/photos/a.jpg", "list-type=2", "photos.s3.example.com", false)
	f.Add("PUT", "/photos/big?partNumber=1&uploadId=x", "", "127.0.0.1:3900", true)
	f.Add("POST", "//", "uploads&delete", "s3.example.com", false)
	f.Fuzz(func(t *testing.T, method, path, query, host string, copySource bool) {
		r := httptest.NewRequest("GET", "/", http.NoBody)
		r.Method = method
		r.URL = &url.URL{Path: path, RawQuery: query}
		r.Host = host
		if copySource {
			r.Header.Set("X-Amz-Copy-Source", "photos/a")
		}
		rt := ResolveHost(r, "s3.example.com")
		if !strings.Contains(path, rt.Key) || (rt.Bucket != "" && !strings.Contains(strings.ToLower(host)+path, rt.Bucket)) {
			t.Fatalf("route %+v does not come from host %q path %q", rt, host, path)
		}
	})
}

// FuzzXMLBodies sends arbitrary XML to the two operations that parse it.
// Whatever arrives, the answer is a proper status and never a panic.
func FuzzXMLBodies(f *testing.F) {
	f.Add(`<Delete><Quiet>true</Quiet><Object><Key>a</Key></Object></Delete>`)
	f.Add(`<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"x"</ETag></Part></CompleteMultipartUpload>`)
	f.Add(`<!DOCTYPE a [<!ENTITY b "c">]><Delete>&b;</Delete>`)
	f.Fuzz(func(t *testing.T, body string) {
		hs := newHarness()
		hs.objects.deleteMany = func(_ string, keys []string) ([]object.DeleteResult, error) {
			out := make([]object.DeleteResult, len(keys))
			for i, k := range keys {
				out[i].Key = k
			}
			return out, nil
		}
		hs.objects.complete = func(object.CompleteInput) (meta.Object, error) { return meta.Object{ETag: `"e"`}, nil }
		for _, target := range []string{"/photos?delete", "/photos/a?uploadId=u"} {
			rec := hs.do("POST", target, body)
			if rec.Code != http.StatusOK && rec.Code != http.StatusBadRequest {
				t.Fatalf("POST %s = %d %s", target, rec.Code, rec.Body)
			}
			if strings.Contains(hs.logs.String(), "panic") {
				t.Fatalf("panic: %s", hs.logs.String())
			}
		}
	})
}

// FuzzCopySource parses arbitrary x-amz-copy-source values.
func FuzzCopySource(f *testing.F) {
	for _, s := range []string{"photos/a.jpg", "/photos/dir/a%20b", "photos/a?versionId=1", "%", "photos", "/"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, v string) {
		h := http.Header{}
		h.Set("X-Amz-Copy-Source", v)
		bucket, key, err := copySource(h)
		if err == nil && (bucket == "" || key == "") {
			t.Fatalf("copySource(%q) accepted an empty bucket or key", v)
		}
	})
}
