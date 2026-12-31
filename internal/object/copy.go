package object

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gewall/jolang/internal/meta"
)

// ErrCopyToSelf means CopyObject named the same source and destination
// without replacing the metadata, which would change nothing.
var ErrCopyToSelf = errors.New("copying an object onto itself requires replacing its metadata")

// CopyInput copies an object.
type CopyInput struct {
	SrcBucket, SrcKey string
	DstBucket, DstKey string
	// Cond holds the x-amz-copy-source-if-* preconditions on the source.
	Cond Conditions
	// ReplaceMetadata takes Headers and UserMeta instead of the source's.
	ReplaceMetadata bool
	Headers         meta.Headers
	UserMeta        map[string]string
}

// Copy makes DstBucket/DstKey a copy of the source object. No data moves:
// the copy references the same blocks, which stay alive as long as either
// object does.
func (s *Service) Copy(ctx context.Context, in CopyInput) (meta.Object, error) {
	if err := ValidateKey(in.DstKey); err != nil {
		return meta.Object{}, err
	}
	if in.SrcBucket == in.DstBucket && in.SrcKey == in.DstKey && !in.ReplaceMetadata {
		return meta.Object{}, ErrCopyToSelf
	}
	if in.ReplaceMetadata && userMetaSize(in.UserMeta) > MaxUserMetaSize {
		return meta.Object{}, ErrMetadataTooLarge
	}
	src, err := s.copySource(ctx, in.SrcBucket, in.SrcKey, in.Cond)
	if err != nil {
		return meta.Object{}, err
	}
	if err := s.checkSpace(); err != nil {
		return meta.Object{}, err
	}
	dst := src
	dst.Bucket, dst.Key = in.DstBucket, in.DstKey
	dst.Modified = s.now().UTC().Truncate(time.Millisecond)
	if in.ReplaceMetadata {
		dst.Headers, dst.UserMeta = in.Headers, in.UserMeta
	}
	if err := s.meta.PutObject(ctx, dst); err != nil {
		return meta.Object{}, err
	}
	return dst, nil
}

// copySource loads a copy source and applies its preconditions. For a copy
// every failed precondition is 412: there is no "not modified" outcome.
func (s *Service) copySource(ctx context.Context, bucket, key string, cond Conditions) (meta.Object, error) {
	src, err := s.meta.GetObject(ctx, bucket, key)
	if err != nil {
		return meta.Object{}, err
	}
	if err := cond.evaluate(src); err != nil {
		return meta.Object{}, ErrPreconditionFailed
	}
	return src, nil
}

// UploadPartCopyInput fills a part of a multipart upload from (a range of)
// an existing object.
type UploadPartCopyInput struct {
	SrcBucket, SrcKey     string
	Cond                  Conditions
	Range                 string // x-amz-copy-source-range, "bytes=first-last"; "" for the whole object
	Bucket, Key, UploadID string
	PartNumber            int
}

// UploadPartCopy reads the source range through the verifying block reader
// and stores it as a part, exactly as an uploaded part would be. Whole
// blocks that line up deduplicate onto the existing block files.
func (s *Service) UploadPartCopy(ctx context.Context, in UploadPartCopyInput) (meta.Part, error) {
	src, err := s.copySource(ctx, in.SrcBucket, in.SrcKey, in.Cond)
	if err != nil {
		return meta.Part{}, err
	}
	start, end := int64(0), src.Size-1
	if in.Range != "" {
		if start, end, err = parseCopyRange(in.Range, src.Size); err != nil {
			return meta.Part{}, err
		}
	}
	body := newReader(ctx, s.blocks, src, start, end+1)
	defer body.Close()
	return s.UploadPart(ctx, UploadPartInput{
		Bucket: in.Bucket, Key: in.Key, UploadID: in.UploadID, PartNumber: in.PartNumber,
		Body: body, Size: end - start + 1,
	})
}

// parseCopyRange is stricter than a Range header: S3 accepts only
// "bytes=first-last" inside the object, and rejects anything else.
func parseCopyRange(v string, size int64) (int64, int64, error) {
	spec, ok := strings.CutPrefix(v, "bytes=")
	if !ok {
		return 0, 0, ErrInvalidRange
	}
	first, last, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, 0, ErrInvalidRange
	}
	start, err1 := strconv.ParseInt(first, 10, 64)
	end, err2 := strconv.ParseInt(last, 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start || end >= size {
		return 0, 0, ErrInvalidRange
	}
	return start, end, nil
}
