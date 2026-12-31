package s3api

import (
	"errors"

	"github.com/gewall/jolang/internal/auth"
	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/diskspace"
	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

// errorMap translates domain errors into S3 errors. It is the only place
// that knows both vocabularies; services never mention S3 error codes.
var errorMap = []struct {
	domain error
	s3     Error
	// detail copies the domain error's text into the S3 message, for errors
	// whose detail helps the client and reveals nothing internal.
	detail bool
}{
	{auth.ErrMissing, ErrAccessDenied, false},
	{auth.ErrMalformed, ErrAuthorizationHeaderMalformed, true},
	{auth.ErrUnknownKey, ErrInvalidAccessKeyID, false},
	{auth.ErrSignatureMismatch, ErrSignatureDoesNotMatch, false},
	{auth.ErrTimeSkewed, ErrRequestTimeTooSkewed, false},
	{auth.ErrExpired, ErrAccessDenied.WithMessage("Request has expired."), false},
	{auth.ErrUnsupported, ErrNotImplemented, true},
	{auth.ErrPayloadMismatch, ErrContentSHA256Mismatch, false},
	{auth.ErrMalformedChunk, ErrIncompleteBody, true},
	{auth.ErrChecksumMismatch, ErrBadDigest, false},

	{bucket.ErrAccessDenied, ErrAccessDenied, false},
	{bucket.ErrInvalidName, ErrInvalidBucketName, true},
	{bucket.ErrAlreadyOwnedByYou, ErrBucketAlreadyOwned, false},
	{bucket.ErrAlreadyExists, ErrBucketAlreadyExists, false},

	{meta.ErrBucketNotFound, ErrNoSuchBucket, false},
	{meta.ErrBucketNotEmpty, ErrBucketNotEmpty, false},
	{meta.ErrObjectNotFound, ErrNoSuchKey, false},
	{meta.ErrUploadNotFound, ErrNoSuchUpload, false},

	{diskspace.ErrLow, ErrInsufficientStorage, false},

	{object.ErrInvalidKey, ErrInvalidArgument, true},
	{object.ErrKeyTooLong, ErrKeyTooLong, false},
	{object.ErrEntityTooLarge, ErrEntityTooLarge, false},
	{object.ErrSizeMismatch, ErrIncompleteBody, false},
	{object.ErrBadDigest, ErrBadDigest, false},
	{object.ErrMetadataTooLarge, ErrMetadataTooLarge, false},
	{object.ErrPreconditionFailed, ErrPreconditionFailed, false},
	{object.ErrInvalidRange, ErrInvalidRange, false},
	{object.ErrInvalidDelete, ErrMalformedXML, false},
	{object.ErrInvalidMaxKeys, ErrInvalidArgument, true},
	{object.ErrInvalidPartNumber, ErrInvalidPartNumber, false},
	{object.ErrInvalidPart, ErrInvalidPart, true},
	{object.ErrInvalidPartOrder, ErrInvalidPartOrder, false},
	{object.ErrEntityTooSmall, ErrEntityTooSmall, true},
	{object.ErrInvalidCompletion, ErrMalformedXML, false},
	{object.ErrRangeWithPart, ErrInvalidRequest, true},
	{object.ErrCopyToSelf, ErrInvalidRequest, true},
}

// toS3Error returns the S3 error for err and whether err had an S3 meaning.
// Unknown errors become InternalError.
func toS3Error(err error) (Error, bool) {
	var s3err Error
	if errors.As(err, &s3err) {
		return s3err, true
	}
	for _, m := range errorMap {
		if errors.Is(err, m.domain) {
			if m.detail {
				return m.s3.WithMessage(err.Error()), true
			}
			return m.s3, true
		}
	}
	return ErrInternalError, false
}
