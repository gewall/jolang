// Package meta holds jolang's domain model (buckets, access keys, objects)
// and the errors a metadata store returns.
package meta

import (
	"errors"
	"time"

	"github.com/gewall/jolang/internal/block"
)

// Errors returned by metadata stores.
var (
	ErrBucketNotFound = errors.New("bucket not found")
	ErrBucketExists   = errors.New("bucket already exists")
	ErrBucketNotEmpty = errors.New("bucket not empty")
	ErrObjectNotFound = errors.New("object not found")
	ErrKeyNotFound    = errors.New("access key not found")
	ErrKeyExists      = errors.New("access key already exists")
	ErrUploadNotFound = errors.New("multipart upload not found")
	// ErrPartChanged means a part named by CompleteUpload is gone or was
	// uploaded again since the caller read it.
	ErrPartChanged = errors.New("multipart part missing or changed")
)

// Permission is what an access key may do on a bucket. Values combine.
type Permission uint8

// Permissions. Owner allows deleting the bucket and changing who has access.
const (
	PermRead Permission = 1 << iota
	PermWrite
	PermOwner

	PermAll = PermRead | PermWrite | PermOwner
)

// Has reports whether p includes every permission in q.
func (p Permission) Has(q Permission) bool { return q != 0 && p&q == q }

// Bucket is a named container of objects.
type Bucket struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// Grants maps an access key ID to what it may do. A key that is not in
	// the map has no access at all: the default is deny.
	Grants map[string]Permission `json:"grants"`
}

// Allows reports whether accessKeyID holds every permission in need.
func (b Bucket) Allows(accessKeyID string, need Permission) bool {
	return b.Grants[accessKeyID].Has(need)
}

// AccessKey is an S3 credential. The secret is stored sealed: the store
// never sees it in plain text.
type AccessKey struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	SealedSecret    []byte    `json:"sealed_secret"`
	CanCreateBucket bool      `json:"can_create_bucket"`
	CreatedAt       time.Time `json:"created_at"`
}

// Object is the metadata of one stored object. Its content is either Inline
// (small objects) or split into Blocks, in order.
type Object struct {
	Bucket   string            `json:"bucket"`
	Key      string            `json:"key"`
	Size     int64             `json:"size"`
	ETag     string            `json:"etag"`
	Modified time.Time         `json:"modified"`
	Headers  Headers           `json:"headers"`
	UserMeta map[string]string `json:"user_meta,omitempty"`
	Inline   []byte            `json:"inline,omitempty"`
	Blocks   []block.Ref       `json:"blocks,omitempty"`
	// PartSizes is set for objects assembled by a multipart upload, so a
	// GET can address one part (?partNumber=N).
	PartSizes []int64 `json:"part_sizes,omitempty"`
}

// Upload is a multipart upload in progress. Its ID sorts by initiation time.
type Upload struct {
	ID        string            `json:"id"`
	Bucket    string            `json:"bucket"`
	Key       string            `json:"key"`
	Initiated time.Time         `json:"initiated"`
	Headers   Headers           `json:"headers"`
	UserMeta  map[string]string `json:"user_meta,omitempty"`
}

// Part is one uploaded part of a multipart upload.
type Part struct {
	Number   int         `json:"number"`
	Size     int64       `json:"size"`
	ETag     string      `json:"etag"`
	Modified time.Time   `json:"modified"`
	Blocks   []block.Ref `json:"blocks,omitempty"`
}

// PartRef names the version of a part that CompleteUpload assembles.
type PartRef struct {
	Number int
	ETag   string
}

// Headers are the standard HTTP headers stored with an object and returned
// on GET and HEAD.
type Headers struct {
	ContentType        string `json:"content_type,omitempty"`
	ContentEncoding    string `json:"content_encoding,omitempty"`
	ContentDisposition string `json:"content_disposition,omitempty"`
	ContentLanguage    string `json:"content_language,omitempty"`
	CacheControl       string `json:"cache_control,omitempty"`
	Expires            string `json:"expires,omitempty"`
}

// ScanFunc is called for each object of a scan, in key order. Returning a
// non-empty skipTo moves the scan to the first key >= skipTo; returning stop
// ends it.
type ScanFunc func(o Object) (skipTo string, stop bool)
