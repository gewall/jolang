// Package s3api is the HTTP adapter for the S3 API: it resolves requests to
// operations, calls the services and renders S3 XML responses and errors.
package s3api

import (
	"encoding/xml"
	"errors"
	"io"
	"net/http"
)

// Error is an S3 error response. Handlers return it like any other error;
// anything that is not an Error reaches the client as InternalError, so
// internal details never leak into a response.
type Error struct {
	Code       string
	Message    string
	StatusCode int
}

// Error implements the error interface.
func (e Error) Error() string { return e.Code + ": " + e.Message }

// Is matches on Code alone, so errors.Is(err, ErrNoSuchKey) holds even after
// WithMessage changed the text.
func (e Error) Is(target error) bool {
	var t Error
	return errors.As(target, &t) && t.Code == e.Code
}

// WithMessage returns a copy of e carrying a more specific message.
func (e Error) WithMessage(msg string) Error {
	e.Message = msg
	return e
}

// S3 error codes used by jolang, with the status AWS returns for each.
var (
	ErrAccessDenied          = Error{"AccessDenied", "Access Denied.", http.StatusForbidden}
	ErrBadDigest             = Error{"BadDigest", "The Content-MD5 or checksum you specified did not match what we received.", http.StatusBadRequest}
	ErrBucketAlreadyOwned    = Error{"BucketAlreadyOwnedByYou", "Your previous request to create the named bucket succeeded and you already own it.", http.StatusConflict}
	ErrBucketNotEmpty        = Error{"BucketNotEmpty", "The bucket you tried to delete is not empty.", http.StatusConflict}
	ErrEntityTooLarge        = Error{"EntityTooLarge", "Your proposed upload exceeds the maximum allowed object size.", http.StatusBadRequest}
	ErrInternalError         = Error{"InternalError", "We encountered an internal error. Please try again.", http.StatusInternalServerError}
	ErrInvalidAccessKeyID    = Error{"InvalidAccessKeyId", "The access key ID you provided does not exist in our records.", http.StatusForbidden}
	ErrInvalidArgument       = Error{"InvalidArgument", "Invalid argument.", http.StatusBadRequest}
	ErrInvalidBucketName     = Error{"InvalidBucketName", "The specified bucket is not valid.", http.StatusBadRequest}
	ErrInvalidPart           = Error{"InvalidPart", "One or more of the specified parts could not be found.", http.StatusBadRequest}
	ErrInvalidPartOrder      = Error{"InvalidPartOrder", "The list of parts was not in ascending order.", http.StatusBadRequest}
	ErrInvalidRange          = Error{"InvalidRange", "The requested range is not satisfiable.", http.StatusRequestedRangeNotSatisfiable}
	ErrInvalidRequest        = Error{"InvalidRequest", "Invalid request.", http.StatusBadRequest}
	ErrMalformedXML          = Error{"MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema.", http.StatusBadRequest}
	ErrMethodNotAllowed      = Error{"MethodNotAllowed", "The specified method is not allowed against this resource.", http.StatusMethodNotAllowed}
	ErrMissingContentLength  = Error{"MissingContentLength", "You must provide the Content-Length HTTP header.", http.StatusLengthRequired}
	ErrNoSuchBucket          = Error{"NoSuchBucket", "The specified bucket does not exist.", http.StatusNotFound}
	ErrNoSuchKey             = Error{"NoSuchKey", "The specified key does not exist.", http.StatusNotFound}
	ErrNoSuchUpload          = Error{"NoSuchUpload", "The specified multipart upload does not exist.", http.StatusNotFound}
	ErrNotImplemented        = Error{"NotImplemented", "A header or query you provided implies functionality that is not implemented.", http.StatusNotImplemented}
	ErrPreconditionFailed    = Error{"PreconditionFailed", "At least one of the preconditions you specified did not hold.", http.StatusPreconditionFailed}
	ErrRequestTimeTooSkewed  = Error{"RequestTimeTooSkewed", "The difference between the request time and the server's time is too large.", http.StatusForbidden}
	ErrSignatureDoesNotMatch = Error{"SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided.", http.StatusForbidden}
	ErrSlowDown              = Error{"SlowDown", "Please reduce your request rate.", http.StatusServiceUnavailable}

	// Not an AWS code: AWS never runs out. 507 is not retried by the SDKs.
	ErrInsufficientStorage = Error{"InsufficientStorage", "The server is almost out of disk space and refuses new data.", http.StatusInsufficientStorage}

	ErrAuthorizationHeaderMalformed = Error{"AuthorizationHeaderMalformed", "The authorization header is malformed.", http.StatusBadRequest}
	ErrBucketAlreadyExists          = Error{"BucketAlreadyExists", "The requested bucket name is not available.", http.StatusConflict}
	ErrContentSHA256Mismatch        = Error{"XAmzContentSHA256Mismatch", "The provided 'x-amz-content-sha256' header does not match what was computed.", http.StatusBadRequest}
	ErrIncompleteBody               = Error{"IncompleteBody", "You did not provide the number of bytes specified by the Content-Length HTTP header.", http.StatusBadRequest}
	ErrInvalidDigest                = Error{"InvalidDigest", "The Content-MD5 or checksum you specified is not valid.", http.StatusBadRequest}
	ErrKeyTooLong                   = Error{"KeyTooLongError", "Your key is too long.", http.StatusBadRequest}
	ErrMetadataTooLarge             = Error{"MetadataTooLarge", "Your metadata headers exceed the maximum allowed metadata size.", http.StatusBadRequest}
	ErrEntityTooSmall               = Error{"EntityTooSmall", "Your proposed upload is smaller than the minimum allowed object size.", http.StatusBadRequest}
	ErrInvalidPartNumber            = Error{"InvalidPartNumber", "The requested partnumber is not satisfiable.", http.StatusRequestedRangeNotSatisfiable}
)

// errorResponse is the XML body of an S3 error.
type errorResponse struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string   `xml:"Code"`
	Message   string   `xml:"Message"`
	Resource  string   `xml:"Resource,omitempty"`
	RequestID string   `xml:"RequestId"`
}

// writeError renders err as an S3 XML error response.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var s3err Error
	if !errors.As(err, &s3err) {
		s3err = ErrInternalError
	}
	h := w.Header()
	h.Set("Content-Type", "application/xml")
	h.Del("Content-Length")
	w.WriteHeader(s3err.StatusCode)
	if r.Method == http.MethodHead {
		return // HEAD responses carry the status code only.
	}
	body := errorResponse{
		Code:      s3err.Code,
		Message:   s3err.Message,
		Resource:  r.URL.Path,
		RequestID: RequestID(r.Context()),
	}
	// Write errors mean the client went away; there is no one left to tell.
	_, _ = io.WriteString(w, xml.Header)
	_ = xml.NewEncoder(w).Encode(body)
}
