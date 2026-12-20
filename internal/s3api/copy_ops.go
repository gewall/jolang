package s3api

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/url"
	"strings"

	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

type copyObjectResult struct {
	XMLName      xml.Name `xml:"CopyObjectResult"`
	Xmlns        string   `xml:"xmlns,attr"`
	LastModified string   `xml:"LastModified"`
	ETag         string   `xml:"ETag"`
}

type copyPartResult struct {
	XMLName      xml.Name `xml:"CopyPartResult"`
	Xmlns        string   `xml:"xmlns,attr"`
	LastModified string   `xml:"LastModified"`
	ETag         string   `xml:"ETag"`
}

// copySource parses x-amz-copy-source: "[/]bucket/key[?versionId=...]",
// URL-encoded.
func copySource(h http.Header) (bucket, key string, err error) {
	raw := h.Get("X-Amz-Copy-Source")
	path, query, _ := strings.Cut(raw, "?")
	if query != "" {
		q, err := url.ParseQuery(query)
		if err != nil {
			return "", "", ErrInvalidArgument.WithMessage("Invalid copy source.")
		}
		if v := q.Get("versionId"); v != "" && v != "null" {
			return "", "", ErrNotImplemented.WithMessage("Object versions are not supported by jolang.")
		}
	}
	decoded, err := url.PathUnescape(path)
	if err != nil {
		return "", "", ErrInvalidArgument.WithMessage("Invalid copy source encoding.")
	}
	bucket, key, _ = strings.Cut(strings.TrimPrefix(decoded, "/"), "/")
	if bucket == "" || key == "" {
		return "", "", ErrInvalidArgument.WithMessage("Copy source must be bucket/key.")
	}
	return bucket, key, nil
}

// copyConditions reads the x-amz-copy-source-if-* headers.
func copyConditions(h http.Header) object.Conditions {
	ims, _ := http.ParseTime(h.Get("X-Amz-Copy-Source-If-Modified-Since"))
	ius, _ := http.ParseTime(h.Get("X-Amz-Copy-Source-If-Unmodified-Since"))
	return object.Conditions{
		IfMatch:           h.Get("X-Amz-Copy-Source-If-Match"),
		IfNoneMatch:       h.Get("X-Amz-Copy-Source-If-None-Match"),
		IfModifiedSince:   ims,
		IfUnmodifiedSince: ius,
	}
}

// authorizeCopy checks read access on the source and write access on the
// destination, and returns the source.
func (a *api) authorizeCopy(c *call) (bucket, key string, err error) {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermWrite); err != nil {
		return "", "", err
	}
	if bucket, key, err = copySource(c.r.Header); err != nil {
		return "", "", err
	}
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, bucket, meta.PermRead); err != nil {
		return "", "", err
	}
	return bucket, key, nil
}

func (a *api) copyObject(c *call) error {
	srcBucket, srcKey, err := a.authorizeCopy(c)
	if err != nil {
		return err
	}
	h := c.r.Header
	if err := rejectUnsupportedHeaders(h); err != nil {
		return err
	}
	in := object.CopyInput{
		SrcBucket: srcBucket, SrcKey: srcKey,
		DstBucket: c.route.Bucket, DstKey: c.route.Key,
		Cond: copyConditions(h),
	}
	switch strings.ToUpper(h.Get("X-Amz-Metadata-Directive")) {
	case "", "COPY":
	case "REPLACE":
		in.ReplaceMetadata, in.Headers, in.UserMeta = true, headersFrom(h), userMetaFrom(h)
	default:
		return ErrInvalidArgument.WithMessage("x-amz-metadata-directive must be COPY or REPLACE.")
	}
	o, err := a.objects.Copy(c.ctx(), in)
	if err != nil {
		return err
	}
	return writeXML(c.w, copyObjectResult{Xmlns: s3Namespace, LastModified: xmlTime(o.Modified), ETag: o.ETag})
}

func (a *api) uploadPartCopy(c *call) error {
	srcBucket, srcKey, err := a.authorizeCopy(c)
	if err != nil {
		return err
	}
	q := c.r.URL.Query()
	n, err := partNumber(q)
	if err != nil {
		return err
	}
	p, err := a.objects.UploadPartCopy(c.ctx(), object.UploadPartCopyInput{
		SrcBucket: srcBucket, SrcKey: srcKey, Cond: copyConditions(c.r.Header),
		Range:  c.r.Header.Get("X-Amz-Copy-Source-Range"),
		Bucket: c.route.Bucket, Key: c.route.Key, UploadID: q.Get("uploadId"), PartNumber: n,
	})
	if err != nil {
		return err
	}
	return writeXML(c.w, copyPartResult{Xmlns: s3Namespace, LastModified: xmlTime(p.Modified), ETag: p.ETag})
}

// copier is the part of the object service the copy operations use.
type copier interface {
	Copy(ctx context.Context, in object.CopyInput) (meta.Object, error)
	UploadPartCopy(ctx context.Context, in object.UploadPartCopyInput) (meta.Part, error)
}
