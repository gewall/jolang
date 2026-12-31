package object

import (
	"bytes"
	"context"
	"crypto/md5" // #nosec G501 -- S3 multipart ETags are MD5 by specification.
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/gewall/jolang/internal/meta"
)

// Multipart limits from the S3 specification.
const (
	MinPartSize       = 5 << 20 // every part but the last
	MaxPartSize       = 5 << 30
	MaxPartNumber     = 10000
	MaxMultipartSize  = 5 << 40 // largest object a multipart upload may assemble
	MaxListParts      = 1000
	MaxListUploads    = 1000
	uploadIDHexLength = 48
)

// Multipart errors.
var (
	ErrInvalidPartNumber = errors.New("part number must be between 1 and 10000")
	ErrInvalidPart       = errors.New("part not found or its ETag does not match")
	ErrInvalidPartOrder  = errors.New("parts must be listed in ascending order")
	ErrEntityTooSmall    = errors.New("part smaller than the minimum allowed size")
	ErrInvalidCompletion = errors.New("a completion must list 1 to 10000 parts")
	ErrRangeWithPart     = errors.New("range and partNumber cannot be combined")
)

// CreateUploadInput starts a multipart upload.
type CreateUploadInput struct {
	Bucket, Key string
	Headers     meta.Headers
	UserMeta    map[string]string
}

// CreateUpload starts a multipart upload. Its headers and user metadata
// become the object's when the upload completes.
func (s *Service) CreateUpload(ctx context.Context, in CreateUploadInput) (meta.Upload, error) {
	if err := ValidateKey(in.Key); err != nil {
		return meta.Upload{}, err
	}
	if userMetaSize(in.UserMeta) > MaxUserMetaSize {
		return meta.Upload{}, ErrMetadataTooLarge
	}
	if err := s.checkSpace(); err != nil {
		return meta.Upload{}, err
	}
	now := s.now().UTC()
	id, err := s.newUploadID(now)
	if err != nil {
		return meta.Upload{}, err
	}
	u := meta.Upload{
		ID: id, Bucket: in.Bucket, Key: in.Key, Initiated: now.Truncate(time.Millisecond),
		Headers: in.Headers, UserMeta: in.UserMeta,
	}
	if err := s.meta.CreateUpload(ctx, u); err != nil {
		return meta.Upload{}, err
	}
	return u, nil
}

// newUploadID returns 48 hex characters: the start time in nanoseconds, so
// IDs sort by initiation, then 128 random bits, so they cannot be guessed.
func (s *Service) newUploadID(now time.Time) (string, error) {
	b := make([]byte, 24)
	binary.BigEndian.PutUint64(b, uint64(now.UnixNano())) // #nosec G115 -- times after 1970.
	if _, err := io.ReadFull(s.rand, b[8:]); err != nil {
		return "", fmt.Errorf("generate upload ID: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// checkUploadID rejects IDs jolang never issues, before they reach storage.
func checkUploadID(id string) error {
	if len(id) != uploadIDHexLength {
		return meta.ErrUploadNotFound
	}
	if _, err := hex.DecodeString(id); err != nil {
		return meta.ErrUploadNotFound
	}
	return nil
}

// UploadPartInput is one part of a multipart upload.
type UploadPartInput struct {
	Bucket, Key, UploadID string
	PartNumber            int
	Body                  io.Reader
	Size                  int64
	ContentMD5            []byte
}

// UploadPart stores one part. Uploading the same part number again replaces
// it. As with Put, blocks are synced before the part is recorded.
func (s *Service) UploadPart(ctx context.Context, in UploadPartInput) (meta.Part, error) {
	if in.PartNumber < 1 || in.PartNumber > MaxPartNumber {
		return meta.Part{}, ErrInvalidPartNumber
	}
	if in.Size > MaxPartSize {
		return meta.Part{}, ErrEntityTooLarge
	}
	if in.Size < 0 {
		return meta.Part{}, ErrSizeMismatch
	}
	if err := checkUploadID(in.UploadID); err != nil {
		return meta.Part{}, err
	}
	// Fail before reading gigabytes into an upload that does not exist.
	if _, err := s.meta.GetUpload(ctx, in.Bucket, in.Key, in.UploadID); err != nil {
		return meta.Part{}, err
	}
	c, err := s.writeContent(ctx, in.Body, in.Size, false)
	if err != nil {
		return meta.Part{}, err
	}
	if in.ContentMD5 != nil && !bytes.Equal(in.ContentMD5, c.md5) {
		return meta.Part{}, ErrBadDigest
	}
	p := meta.Part{
		Number: in.PartNumber, Size: in.Size, ETag: `"` + hex.EncodeToString(c.md5) + `"`,
		Modified: s.now().UTC().Truncate(time.Millisecond), Blocks: c.blocks,
	}
	if err := s.meta.PutPart(ctx, in.Bucket, in.Key, in.UploadID, p); err != nil {
		return meta.Part{}, err
	}
	return p, nil
}

// CompletedPart is a part named in a CompleteMultipartUpload request.
type CompletedPart struct {
	Number int
	ETag   string
}

// CompleteInput finishes a multipart upload.
type CompleteInput struct {
	Bucket, Key, UploadID string
	Parts                 []CompletedPart
}

// CompleteUpload assembles the listed parts into the object, which becomes
// visible atomically, replacing any object at the key.
func (s *Service) CompleteUpload(ctx context.Context, in CompleteInput) (meta.Object, error) {
	if err := checkUploadID(in.UploadID); err != nil {
		return meta.Object{}, err
	}
	if len(in.Parts) == 0 || len(in.Parts) > MaxPartNumber {
		return meta.Object{}, ErrInvalidCompletion
	}
	for i := 1; i < len(in.Parts); i++ {
		if in.Parts[i].Number <= in.Parts[i-1].Number {
			return meta.Object{}, ErrInvalidPartOrder
		}
	}
	upload, err := s.meta.GetUpload(ctx, in.Bucket, in.Key, in.UploadID)
	if err != nil {
		return meta.Object{}, err
	}
	stored, err := s.meta.ListParts(ctx, in.Bucket, in.Key, in.UploadID)
	if err != nil {
		return meta.Object{}, err
	}
	byNumber := make(map[int]meta.Part, len(stored))
	for _, p := range stored {
		byNumber[p.Number] = p
	}

	obj := meta.Object{
		Bucket: in.Bucket, Key: in.Key,
		Headers: upload.Headers, UserMeta: upload.UserMeta,
	}
	used := make([]meta.PartRef, len(in.Parts))
	etagSum := md5.New() // #nosec G401 -- ETag, see import.
	for i, want := range in.Parts {
		p, ok := byNumber[want.Number]
		if !ok || unquote(p.ETag) != unquote(want.ETag) {
			return meta.Object{}, fmt.Errorf("%w: part %d", ErrInvalidPart, want.Number)
		}
		if i < len(in.Parts)-1 && p.Size < s.minPartSize {
			return meta.Object{}, fmt.Errorf("%w: part %d has %d bytes", ErrEntityTooSmall, p.Number, p.Size)
		}
		raw, err := hex.DecodeString(unquote(p.ETag))
		if err != nil {
			return meta.Object{}, fmt.Errorf("part %d has a corrupt ETag: %w", p.Number, err)
		}
		etagSum.Write(raw)
		used[i] = meta.PartRef{Number: p.Number, ETag: p.ETag}
		obj.Size += p.Size
		obj.Blocks = append(obj.Blocks, p.Blocks...)
		obj.PartSizes = append(obj.PartSizes, p.Size)
	}
	if obj.Size > MaxMultipartSize {
		return meta.Object{}, ErrEntityTooLarge
	}
	obj.ETag = `"` + hex.EncodeToString(etagSum.Sum(nil)) + "-" + strconv.Itoa(len(in.Parts)) + `"`
	obj.Modified = s.now().UTC().Truncate(time.Millisecond)

	err = s.meta.CompleteUpload(ctx, in.UploadID, used, obj)
	if errors.Is(err, meta.ErrPartChanged) {
		return meta.Object{}, fmt.Errorf("%w: %w", ErrInvalidPart, err)
	}
	if err != nil {
		return meta.Object{}, err
	}
	return obj, nil
}

// AbortUpload discards a multipart upload and its parts.
func (s *Service) AbortUpload(ctx context.Context, bucket, key, uploadID string) error {
	if err := checkUploadID(uploadID); err != nil {
		return err
	}
	return s.meta.AbortUpload(ctx, bucket, key, uploadID)
}

// ListPartsInput pages through the parts of an upload.
type ListPartsInput struct {
	Bucket, Key, UploadID string
	After                 int // part-number-marker, exclusive
	MaxParts              int // 0 or more than MaxListParts means MaxListParts
}

// ListPartsOutput is one page of parts.
type ListPartsOutput struct {
	Upload      meta.Upload
	Parts       []meta.Part
	IsTruncated bool
	NextAfter   int
}

// ListParts returns the uploaded parts in part-number order.
func (s *Service) ListParts(ctx context.Context, in ListPartsInput) (ListPartsOutput, error) {
	if err := checkUploadID(in.UploadID); err != nil {
		return ListPartsOutput{}, err
	}
	upload, err := s.meta.GetUpload(ctx, in.Bucket, in.Key, in.UploadID)
	if err != nil {
		return ListPartsOutput{}, err
	}
	all, err := s.meta.ListParts(ctx, in.Bucket, in.Key, in.UploadID)
	if err != nil {
		return ListPartsOutput{}, err
	}
	limit := MaxListParts
	if in.MaxParts > 0 && in.MaxParts < limit {
		limit = in.MaxParts
	}
	out := ListPartsOutput{Upload: upload}
	for _, p := range all {
		if p.Number <= in.After {
			continue
		}
		if len(out.Parts) == limit {
			out.IsTruncated = true
			out.NextAfter = out.Parts[len(out.Parts)-1].Number
			break
		}
		p.Blocks = nil // listings carry metadata only
		out.Parts = append(out.Parts, p)
	}
	return out, nil
}

// ListUploadsInput pages through the multipart uploads of a bucket.
type ListUploadsInput struct {
	Bucket, Prefix string
	// KeyMarker and UploadIDMarker resume after that upload; with only
	// KeyMarker, after every upload of that key.
	KeyMarker, UploadIDMarker string
	MaxUploads                int // 0 or more than MaxListUploads means MaxListUploads
}

// ListUploadsOutput is one page of uploads.
type ListUploadsOutput struct {
	Uploads            []meta.Upload
	IsTruncated        bool
	NextKeyMarker      string
	NextUploadIDMarker string
}

// ListUploads returns uploads in progress, by key, then by initiation time.
func (s *Service) ListUploads(ctx context.Context, in ListUploadsInput) (ListUploadsOutput, error) {
	limit := MaxListUploads
	if in.MaxUploads > 0 && in.MaxUploads < limit {
		limit = in.MaxUploads
	}
	var out ListUploadsOutput
	err := s.meta.ScanUploads(ctx, in.Bucket, in.Prefix, func(u meta.Upload) bool {
		if u.Key < in.KeyMarker || (u.Key == in.KeyMarker && (in.UploadIDMarker == "" || u.ID <= in.UploadIDMarker)) {
			return false
		}
		if len(out.Uploads) == limit {
			out.IsTruncated = true
			last := out.Uploads[len(out.Uploads)-1]
			out.NextKeyMarker, out.NextUploadIDMarker = last.Key, last.ID
			return true
		}
		out.Uploads = append(out.Uploads, u)
		return false
	})
	if err != nil {
		return ListUploadsOutput{}, err
	}
	return out, nil
}

// partRange returns the byte range of part n of o (1-based). An object that
// was not uploaded in parts has a single part.
func partRange(o meta.Object, n int) (*ByteRange, error) {
	sizes := o.PartSizes
	if sizes == nil {
		sizes = []int64{o.Size}
	}
	if n < 1 || n > len(sizes) {
		return nil, ErrInvalidPartNumber
	}
	var start int64
	for _, sz := range sizes[:n-1] {
		start += sz
	}
	if sizes[n-1] == 0 {
		return nil, nil // an empty part: send the (empty) body as a whole
	}
	return &ByteRange{Start: start, End: start + sizes[n-1] - 1}, nil
}

// partsCount is reported as x-amz-mp-parts-count.
func partsCount(o meta.Object) int { return len(o.PartSizes) }
