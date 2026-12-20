package s3api

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// Operation names one S3 API operation, spelled as in the AWS API reference.
type Operation string

// Operations recognised by the router. Unknown covers everything else and is
// answered with NotImplemented.
const (
	OpUnknown Operation = "Unknown"

	OpListBuckets       Operation = "ListBuckets"
	OpCreateBucket      Operation = "CreateBucket"
	OpHeadBucket        Operation = "HeadBucket"
	OpDeleteBucket      Operation = "DeleteBucket"
	OpGetBucketLocation Operation = "GetBucketLocation"

	OpListObjects          Operation = "ListObjects"
	OpListObjectsV2        Operation = "ListObjectsV2"
	OpListMultipartUploads Operation = "ListMultipartUploads"
	OpDeleteObjects        Operation = "DeleteObjects"

	OpPutObject    Operation = "PutObject"
	OpCopyObject   Operation = "CopyObject"
	OpGetObject    Operation = "GetObject"
	OpHeadObject   Operation = "HeadObject"
	OpDeleteObject Operation = "DeleteObject"

	OpCreateMultipartUpload   Operation = "CreateMultipartUpload"
	OpUploadPart              Operation = "UploadPart"
	OpUploadPartCopy          Operation = "UploadPartCopy"
	OpCompleteMultipartUpload Operation = "CompleteMultipartUpload"
	OpAbortMultipartUpload    Operation = "AbortMultipartUpload"
	OpListParts               Operation = "ListParts"
)

// Route is what a request resolves to: an operation and its target.
type Route struct {
	Op     Operation
	Bucket string
	Key    string
}

// subresources are query parameters that select an S3 API jolang does not
// implement (ACLs, policies, tagging...). A request carrying one must never
// fall through to a plain object or bucket operation: GET /bucket/key?acl is
// not GetObject.
var subresources = []string{
	"accelerate", "acl", "analytics", "attributes", "cors", "encryption",
	"intelligent-tiering", "inventory", "legal-hold", "lifecycle", "logging",
	"metadata-table", "metrics", "notification", "object-lock", "ownershipControls",
	"policy", "policyStatus", "publicAccessBlock", "replication", "requestPayment",
	"restore", "retention", "select", "tagging", "torrent", "versioning",
	"versionId", "versions", "website",
}

// Resolve maps a path-style request (/bucket/key) to an S3 operation.
// It never fails: anything it cannot map resolves to OpUnknown.
func Resolve(r *http.Request) Route { return ResolveHost(r, "") }

// ResolveHost is Resolve with virtual-host addressing: when the Host is
// <bucket>.<rootDomain>, the bucket comes from the host and the whole path
// is the key. Requests to rootDomain itself, or to any other host, are
// path-style.
func ResolveHost(r *http.Request, rootDomain string) Route {
	bucket, key := splitPath(r.URL.Path)
	if b, ok := hostBucket(r.Host, rootDomain); ok {
		bucket, key = b, strings.TrimPrefix(r.URL.Path, "/")
	}
	rt := Route{Op: OpUnknown, Bucket: bucket, Key: key}
	q := r.URL.Query()
	switch {
	case bucket == "" && key == "":
		rt.Op = resolveService(r.Method)
	case bucket == "":
		// A path such as "//key" has no bucket to act on.
	case hasSubresource(q):
		// Unsupported sub-API: keep OpUnknown.
	case key == "":
		rt.Op = resolveBucket(r.Method, q)
	default:
		rt.Op = resolveObject(r.Method, q, r.Header.Get("X-Amz-Copy-Source") != "")
	}
	return rt
}

// splitPath splits "/bucket/some/key" into "bucket" and "some/key".
// The key keeps every further slash: in S3 a key is an opaque string.
func splitPath(p string) (bucket, key string) {
	bucket, key, _ = strings.Cut(strings.TrimPrefix(p, "/"), "/")
	return bucket, key
}

// hostBucket extracts the bucket from a virtual-host style Host header.
func hostBucket(host, rootDomain string) (string, bool) {
	if rootDomain == "" {
		return "", false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	bucket, ok := strings.CutSuffix(strings.ToLower(host), "."+rootDomain)
	return bucket, ok && bucket != ""
}

func hasSubresource(q url.Values) bool {
	for _, s := range subresources {
		if q.Has(s) {
			return true
		}
	}
	return false
}

func resolveService(method string) Operation {
	if method == http.MethodGet {
		return OpListBuckets
	}
	return OpUnknown
}

func resolveBucket(method string, q url.Values) Operation {
	switch method {
	case http.MethodGet:
		switch {
		case q.Has("location"):
			return OpGetBucketLocation
		case q.Has("uploads"):
			return OpListMultipartUploads
		case q.Get("list-type") == "2":
			return OpListObjectsV2
		default:
			return OpListObjects
		}
	case http.MethodPut:
		return OpCreateBucket
	case http.MethodHead:
		return OpHeadBucket
	case http.MethodDelete:
		return OpDeleteBucket
	case http.MethodPost:
		if q.Has("delete") {
			return OpDeleteObjects
		}
	}
	return OpUnknown
}

func resolveObject(method string, q url.Values, isCopy bool) Operation {
	hasUpload := q.Has("uploadId")
	switch method {
	case http.MethodPut:
		switch {
		case q.Has("partNumber") && hasUpload && isCopy:
			return OpUploadPartCopy
		case q.Has("partNumber") && hasUpload:
			return OpUploadPart
		case q.Has("partNumber") || hasUpload:
			return OpUnknown // half of a multipart request is not a PutObject
		case isCopy:
			return OpCopyObject
		default:
			return OpPutObject
		}
	case http.MethodGet:
		if hasUpload {
			return OpListParts
		}
		return OpGetObject
	case http.MethodHead:
		return OpHeadObject
	case http.MethodDelete:
		if hasUpload {
			return OpAbortMultipartUpload
		}
		return OpDeleteObject
	case http.MethodPost:
		switch {
		case q.Has("uploads"):
			return OpCreateMultipartUpload
		case hasUpload:
			return OpCompleteMultipartUpload
		}
	}
	return OpUnknown
}
