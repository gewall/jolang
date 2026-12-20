package s3api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResolve(t *testing.T) {
	tests := []struct {
		name   string
		method string
		target string
		copy   bool
		want   Route
	}{
		// Service level.
		{"list buckets", "GET", "/", false, Route{OpListBuckets, "", ""}},
		{"PUT on service root", "PUT", "/", false, Route{OpUnknown, "", ""}},
		{"empty bucket with key", "GET", "//key", false, Route{OpUnknown, "", "key"}},

		// Bucket level.
		{"create bucket", "PUT", "/photos", false, Route{OpCreateBucket, "photos", ""}},
		{"create bucket, trailing slash", "PUT", "/photos/", false, Route{OpCreateBucket, "photos", ""}},
		{"head bucket", "HEAD", "/photos", false, Route{OpHeadBucket, "photos", ""}},
		{"delete bucket", "DELETE", "/photos", false, Route{OpDeleteBucket, "photos", ""}},
		{"bucket location", "GET", "/photos?location", false, Route{OpGetBucketLocation, "photos", ""}},
		{"list objects v1", "GET", "/photos?prefix=2026/&delimiter=/", false, Route{OpListObjects, "photos", ""}},
		{"list objects v2", "GET", "/photos?list-type=2&prefix=a", false, Route{OpListObjectsV2, "photos", ""}},
		{"list multipart uploads", "GET", "/photos?uploads", false, Route{OpListMultipartUploads, "photos", ""}},
		{"delete objects", "POST", "/photos?delete", false, Route{OpDeleteObjects, "photos", ""}},
		{"POST bucket without delete", "POST", "/photos", false, Route{OpUnknown, "photos", ""}},
		{"PATCH bucket", "PATCH", "/photos", false, Route{OpUnknown, "photos", ""}},

		// Object level.
		{"put object", "PUT", "/photos/2026/a.jpg", false, Route{OpPutObject, "photos", "2026/a.jpg"}},
		{"copy object", "PUT", "/photos/b.jpg", true, Route{OpCopyObject, "photos", "b.jpg"}},
		{"get object", "GET", "/photos/a.jpg", false, Route{OpGetObject, "photos", "a.jpg"}},
		{"get object part", "GET", "/photos/a.jpg?partNumber=2", false, Route{OpGetObject, "photos", "a.jpg"}},
		{"head object", "HEAD", "/photos/a.jpg", false, Route{OpHeadObject, "photos", "a.jpg"}},
		{"delete object", "DELETE", "/photos/a.jpg", false, Route{OpDeleteObject, "photos", "a.jpg"}},
		{"key keeps double slashes", "GET", "/photos/a//b/", false, Route{OpGetObject, "photos", "a//b/"}},
		{"key is percent-decoded", "GET", "/photos/hello%20world.txt", false, Route{OpGetObject, "photos", "hello world.txt"}},
		{"PATCH object", "PATCH", "/photos/a.jpg", false, Route{OpUnknown, "photos", "a.jpg"}},

		// Multipart.
		{"create multipart upload", "POST", "/photos/big.iso?uploads", false, Route{OpCreateMultipartUpload, "photos", "big.iso"}},
		{"upload part", "PUT", "/photos/big.iso?partNumber=1&uploadId=u1", false, Route{OpUploadPart, "photos", "big.iso"}},
		{"upload part copy", "PUT", "/photos/big.iso?partNumber=1&uploadId=u1", true, Route{OpUploadPartCopy, "photos", "big.iso"}},
		{"part number without upload id", "PUT", "/photos/big.iso?partNumber=1", false, Route{OpUnknown, "photos", "big.iso"}},
		{"upload id without part number", "PUT", "/photos/big.iso?uploadId=u1", false, Route{OpUnknown, "photos", "big.iso"}},
		{"complete multipart upload", "POST", "/photos/big.iso?uploadId=u1", false, Route{OpCompleteMultipartUpload, "photos", "big.iso"}},
		{"abort multipart upload", "DELETE", "/photos/big.iso?uploadId=u1", false, Route{OpAbortMultipartUpload, "photos", "big.iso"}},
		{"list parts", "GET", "/photos/big.iso?uploadId=u1", false, Route{OpListParts, "photos", "big.iso"}},
		{"POST object without query", "POST", "/photos/big.iso", false, Route{OpUnknown, "photos", "big.iso"}},

		// Unsupported sub-APIs must never fall through to plain operations.
		{"object ACL is not GetObject", "GET", "/photos/a.jpg?acl", false, Route{OpUnknown, "photos", "a.jpg"}},
		{"object tagging is not PutObject", "PUT", "/photos/a.jpg?tagging", false, Route{OpUnknown, "photos", "a.jpg"}},
		{"bucket policy is not CreateBucket", "PUT", "/photos?policy", false, Route{OpUnknown, "photos", ""}},
		{"bucket versioning is not ListObjects", "GET", "/photos?versioning", false, Route{OpUnknown, "photos", ""}},
		{"object versions are not ListObjects", "GET", "/photos?versions", false, Route{OpUnknown, "photos", ""}},
		{"bucket CORS is not DeleteBucket", "DELETE", "/photos?cors", false, Route{OpUnknown, "photos", ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.target, http.NoBody)
			if tt.copy {
				r.Header.Set("X-Amz-Copy-Source", "/photos/a.jpg")
			}
			if got := Resolve(r); got != tt.want {
				t.Fatalf("Resolve(%s %s) = %+v, want %+v", tt.method, tt.target, got, tt.want)
			}
		})
	}
}

func TestResolveHost_VirtualHostStyle(t *testing.T) {
	const root = "s3.example.com"
	tests := []struct {
		name, method, host, target string
		want                       Route
	}{
		{"object", "GET", "photos.s3.example.com", "/2026/a.jpg", Route{OpGetObject, "photos", "2026/a.jpg"}},
		{"object behind a port", "PUT", "photos.s3.example.com:3900", "/a.jpg", Route{OpPutObject, "photos", "a.jpg"}},
		{"upper-case host", "GET", "Photos.S3.Example.COM", "/a.jpg", Route{OpGetObject, "photos", "a.jpg"}},
		{"bucket listing", "GET", "photos.s3.example.com", "/?list-type=2", Route{OpListObjectsV2, "photos", ""}},
		{"bucket with dots", "HEAD", "my.photos.s3.example.com", "/", Route{OpHeadBucket, "my.photos", ""}},
		{"key keeps its slashes", "GET", "photos.s3.example.com", "/a//b", Route{OpGetObject, "photos", "a//b"}},
		{"root domain is path-style", "GET", "s3.example.com", "/photos/a.jpg", Route{OpGetObject, "photos", "a.jpg"}},
		{"other host is path-style", "GET", "127.0.0.1:3900", "/photos/a.jpg", Route{OpGetObject, "photos", "a.jpg"}},
		{"look-alike domain is path-style", "GET", "photos.evils3.example.com", "/photos/a.jpg", Route{OpGetObject, "photos", "a.jpg"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.target, http.NoBody)
			r.Host = tt.host
			if got := ResolveHost(r, root); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}

	r := httptest.NewRequest("GET", "/a.jpg", http.NoBody)
	r.Host = "photos.s3.example.com"
	if got := ResolveHost(r, ""); got.Bucket != "a.jpg" {
		t.Fatalf("without a root domain, got %+v, want path-style", got)
	}
}
