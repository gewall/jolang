package s3api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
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
