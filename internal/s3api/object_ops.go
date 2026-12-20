package s3api

import (
	"bytes"
	"context"
	"crypto/md5" // #nosec G501 -- Content-MD5 is an integrity check defined by S3.
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

// maxDeleteBody bounds a DeleteObjects request: 1000 keys of 1024 bytes plus
// XML overhead fit comfortably.
const maxDeleteBody = 2 << 20

func (a *api) putObject(c *call) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermWrite); err != nil {
		return err
	}
	h := c.r.Header
	body, size, sum, err := uploadBody(c.r)
	if err != nil {
		return err
	}
	o, err := a.objects.Put(c.ctx(), object.PutInput{
		Bucket: c.route.Bucket, Key: c.route.Key,
		Body: body, Size: size, ContentMD5: sum,
		Headers: headersFrom(h), UserMeta: userMetaFrom(h),
	})
	if err != nil {
		return err
	}
	c.w.Header().Set("ETag", o.ETag)
	c.w.WriteHeader(http.StatusOK)
	return nil
}

// uploadBody prepares the body of a PutObject or UploadPart: it refuses
// headers jolang cannot honour, and returns the body (wrapped to verify any
// x-amz-checksum-* header), its size and the Content-MD5 digest.
func uploadBody(r *http.Request) (io.Reader, int64, []byte, error) {
	h := r.Header
	if err := rejectUnsupportedHeaders(h); err != nil {
		return nil, 0, nil, err
	}
	size := r.ContentLength
	if isStreaming(h) {
		// Content-Length counts the chunk framing; the object is this long.
		n, err := strconv.ParseInt(h.Get("X-Amz-Decoded-Content-Length"), 10, 64)
		if err != nil || n < 0 {
			return nil, 0, nil, ErrMissingContentLength.WithMessage("aws-chunked uploads need x-amz-decoded-content-length.")
		}
		size = n
	}
	if size < 0 {
		return nil, 0, nil, ErrMissingContentLength
	}
	sum, err := contentMD5(h)
	if err != nil {
		return nil, 0, nil, err
	}
	body, err := verifyChecksum(h, r.Body)
	if err != nil {
		return nil, 0, nil, err
	}
	return body, size, sum, nil
}

func (a *api) getObject(c *call) error  { return a.readObject(c, a.objects.Get) }
func (a *api) headObject(c *call) error { return a.readObject(c, a.objects.Head) }

func (a *api) readObject(c *call, read func(ctx context.Context, in object.GetInput) (object.GetOutput, error)) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermRead); err != nil {
		return err
	}
	in := object.GetInput{
		Bucket: c.route.Bucket, Key: c.route.Key,
		Range: c.r.Header.Get("Range"), Cond: conditionsFrom(c.r.Header),
	}
	if q := c.r.URL.Query(); q.Has("partNumber") {
		n, err := partNumber(q)
		if err != nil {
			return err
		}
		in.PartNumber = n
	}
	out, err := read(c.ctx(), in)
	if errors.Is(err, object.ErrNotModified) {
		setValidators(c.w.Header(), out.Object)
		c.w.WriteHeader(http.StatusNotModified)
		return nil
	}
	if err != nil {
		return err
	}

	h := c.w.Header()
	setObjectHeaders(h, out.Object)
	if out.PartsCount > 0 {
		h.Set("X-Amz-Mp-Parts-Count", strconv.Itoa(out.PartsCount))
	}
	status, length := http.StatusOK, out.Object.Size
	if out.Range != nil {
		status, length = http.StatusPartialContent, out.Range.Length()
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", out.Range.Start, out.Range.End, out.Object.Size))
	}
	h.Set("Content-Length", strconv.FormatInt(length, 10))
	c.w.WriteHeader(status)
	if out.Body == nil {
		return nil
	}
	defer out.Body.Close()
	if _, err := io.Copy(c.w, out.Body); err != nil {
		// Headers are gone: the only honest signal left is to cut the
		// connection, so the client sees a short body, never a wrong one.
		a.logger.LogAttrs(c.ctx(), slog.LevelWarn, "object read aborted",
			slog.String("request_id", RequestID(c.ctx())),
			slog.String("bucket", c.route.Bucket),
			slog.String("key", c.route.Key),
			slog.String("error", err.Error()),
		)
		panic(http.ErrAbortHandler)
	}
	return nil
}

func (a *api) deleteObject(c *call) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermWrite); err != nil {
		return err
	}
	if err := a.objects.Delete(c.ctx(), c.route.Bucket, c.route.Key); err != nil {
		return err
	}
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (a *api) deleteObjects(c *call) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermWrite); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(c.r.Body, maxDeleteBody+1))
	if err != nil {
		return err
	}
	if len(raw) > maxDeleteBody {
		return ErrMalformedXML.WithMessage("The delete request is too large.")
	}
	sum, err := contentMD5(c.r.Header)
	if err != nil {
		return err
	}
	if digest := md5.Sum(raw); sum != nil && !bytes.Equal(sum, digest[:]) { // #nosec G401
		return ErrBadDigest
	}
	var req deleteRequest
	if err := xml.Unmarshal(raw, &req); err != nil {
		return ErrMalformedXML
	}
	keys := make([]string, len(req.Objects))
	for i, o := range req.Objects {
		keys[i] = o.Key
	}
	results, err := a.objects.DeleteMany(c.ctx(), c.route.Bucket, keys)
	if err != nil {
		return err
	}
	resp := deleteResultXML{Xmlns: s3Namespace}
	for _, res := range results {
		if res.Err == nil {
			if !req.Quiet {
				resp.Deleted = append(resp.Deleted, deletedXML{Key: res.Key})
			}
			continue
		}
		s3err, known := toS3Error(res.Err)
		if !known {
			a.logger.LogAttrs(c.ctx(), slog.LevelError, "internal error",
				slog.String("request_id", RequestID(c.ctx())),
				slog.String("error", res.Err.Error()),
			)
		}
		resp.Errors = append(resp.Errors, deleteErrorXML{Key: res.Key, Code: s3err.Code, Message: s3err.Message})
	}
	return writeXML(c.w, resp)
}
