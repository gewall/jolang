// Package auth authenticates S3 requests signed with AWS Signature Version 4,
// in the Authorization header or as a presigned URL.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gewall/jolang/internal/checksum"
	"github.com/gewall/jolang/internal/meta"
)

// Signature Version 4 constants.
const (
	Algorithm        = "AWS4-HMAC-SHA256"
	UnsignedPayload  = "UNSIGNED-PAYLOAD"
	MaxClockSkew     = 15 * time.Minute
	MaxPresignExpiry = 7 * 24 * time.Hour
	amzDateLayout    = "20060102T150405Z"
	service          = "s3"
	terminator       = "aws4_request"
)

// Errors returned by Verify. The adapter maps each to its S3 error code.
var (
	ErrMissing           = errors.New("request is not signed")
	ErrMalformed         = errors.New("malformed authorization")
	ErrUnknownKey        = errors.New("unknown access key")
	ErrSignatureMismatch = errors.New("signature does not match")
	ErrTimeSkewed        = errors.New("request time too skewed")
	ErrExpired           = errors.New("presigned URL expired")
	ErrUnsupported       = errors.New("unsupported payload signing")
	ErrPayloadMismatch   = errors.New("payload does not match x-amz-content-sha256")
)

type keyLookup interface {
	Lookup(ctx context.Context, id string) (meta.AccessKey, string, error)
}

// Identity is an authenticated caller.
type Identity struct {
	AccessKeyID     string
	CanCreateBucket bool
	// PayloadHash is the hex SHA-256 of the body the client signed,
	// UnsignedPayload, or one of the Streaming* modes.
	PayloadHash string

	stream *stream // set for aws-chunked bodies
}

// Streaming reports whether the body is aws-chunked encoded.
func (id Identity) Streaming() bool { return id.stream != nil }

// Verifier checks SigV4 signatures for one region.
type Verifier struct {
	keys   keyLookup
	region string
	now    func() time.Time
}

// NewVerifier returns a Verifier accepting signatures scoped to region.
func NewVerifier(keys keyLookup, region string, now func() time.Time) *Verifier {
	return &Verifier{keys: keys, region: region, now: now}
}

// credential is the parsed Credential: AKID/date/region/service/aws4_request.
type credential struct {
	accessKeyID, date, region, service string
}

func (c credential) scope() string {
	return c.date + "/" + c.region + "/" + c.service + "/" + terminator
}

// signed is everything extracted from a request that the signature covers.
type signed struct {
	cred          credential
	amzDate       string
	signedHeaders []string
	signature     string
	payloadHash   string
	query         url.Values // the query without X-Amz-Signature
}

// Verify authenticates r. It never reads the body: for a signed payload the
// caller wraps the body with Identity.VerifyBody.
func (v *Verifier) Verify(r *http.Request) (Identity, error) {
	authz := r.Header.Get("Authorization")
	q := r.URL.Query()
	presigned := q.Has("X-Amz-Signature") || q.Has("X-Amz-Algorithm")

	var s signed
	var err error
	switch {
	case authz != "" && presigned:
		return Identity{}, fmt.Errorf("%w: both an Authorization header and query signature", ErrMalformed)
	case authz != "":
		s, err = v.fromHeader(r, authz, q)
	case presigned:
		s, err = v.fromQuery(q)
	default:
		return Identity{}, ErrMissing
	}
	if err != nil {
		return Identity{}, err
	}
	if err := checkSignedHeaders(r, s.signedHeaders); err != nil {
		return Identity{}, err
	}

	key, secret, err := v.keys.Lookup(r.Context(), s.cred.accessKeyID)
	if errors.Is(err, meta.ErrKeyNotFound) {
		return Identity{}, ErrUnknownKey
	}
	if err != nil {
		return Identity{}, fmt.Errorf("look up access key: %w", err)
	}

	canonical := canonicalRequest(r, s)
	stringToSign := Algorithm + "\n" + s.amzDate + "\n" + s.cred.scope() + "\n" + hexSHA256([]byte(canonical))
	sigKey := signingKey(secret, s.cred)
	if err := checkSignature(sigKey, stringToSign, s.signature); err != nil {
		return Identity{}, err
	}
	id := Identity{AccessKeyID: key.ID, CanCreateBucket: key.CanCreateBucket, PayloadHash: s.payloadHash}
	if strings.HasPrefix(s.payloadHash, "STREAMING-") {
		id.stream = &stream{
			mode: s.payloadHash, key: sigKey, amzDate: s.amzDate, scope: s.cred.scope(),
			seed: s.signature, trailer: strings.ToLower(r.Header.Get("X-Amz-Trailer")),
		}
	}
	return id, nil
}

func (v *Verifier) fromHeader(r *http.Request, authz string, q url.Values) (signed, error) {
	algo, rest, _ := strings.Cut(authz, " ")
	if algo != Algorithm {
		return signed{}, fmt.Errorf("%w: unsupported algorithm %q", ErrMalformed, algo)
	}
	params := map[string]string{}
	for _, part := range strings.Split(rest, ",") {
		k, val, _ := strings.Cut(strings.TrimSpace(part), "=")
		params[k] = val
	}
	for _, k := range []string{"Credential", "SignedHeaders", "Signature"} {
		if params[k] == "" {
			return signed{}, fmt.Errorf("%w: missing %s", ErrMalformed, k)
		}
	}
	s := signed{
		amzDate:       r.Header.Get("X-Amz-Date"),
		signedHeaders: strings.Split(params["SignedHeaders"], ";"),
		signature:     params["Signature"],
		payloadHash:   r.Header.Get("X-Amz-Content-Sha256"),
		query:         q,
	}
	if s.payloadHash == "" {
		return signed{}, fmt.Errorf("%w: missing x-amz-content-sha256", ErrMalformed)
	}
	if err := checkStreaming(s.payloadHash, r.Header.Get("X-Amz-Trailer")); err != nil {
		return signed{}, err
	}
	var err error
	if s.cred, err = parseCredential(params["Credential"]); err != nil {
		return signed{}, err
	}
	t, err := v.checkScope(s)
	if err != nil {
		return signed{}, err
	}
	if d := v.now().Sub(t); d > MaxClockSkew || d < -MaxClockSkew {
		return signed{}, ErrTimeSkewed
	}
	return s, nil
}

func (v *Verifier) fromQuery(q url.Values) (signed, error) {
	if algo := q.Get("X-Amz-Algorithm"); algo != Algorithm {
		return signed{}, fmt.Errorf("%w: unsupported algorithm %q", ErrMalformed, algo)
	}
	s := signed{
		amzDate:       q.Get("X-Amz-Date"),
		signedHeaders: strings.Split(q.Get("X-Amz-SignedHeaders"), ";"),
		signature:     q.Get("X-Amz-Signature"),
		payloadHash:   q.Get("X-Amz-Content-Sha256"),
	}
	if s.payloadHash == "" {
		s.payloadHash = UnsignedPayload
	}
	if s.signature == "" || q.Get("X-Amz-SignedHeaders") == "" {
		return signed{}, fmt.Errorf("%w: missing X-Amz-Signature or X-Amz-SignedHeaders", ErrMalformed)
	}
	expires, err := strconv.Atoi(q.Get("X-Amz-Expires"))
	if err != nil || expires < 1 || time.Duration(expires)*time.Second > MaxPresignExpiry {
		return signed{}, fmt.Errorf("%w: X-Amz-Expires must be 1 to %d seconds", ErrMalformed, int(MaxPresignExpiry.Seconds()))
	}
	if s.cred, err = parseCredential(q.Get("X-Amz-Credential")); err != nil {
		return signed{}, err
	}
	t, err := v.checkScope(s)
	if err != nil {
		return signed{}, err
	}
	now := v.now()
	if t.Sub(now) > MaxClockSkew {
		return signed{}, ErrTimeSkewed // signed in the future
	}
	if now.After(t.Add(time.Duration(expires) * time.Second)) {
		return signed{}, ErrExpired
	}
	s.query = url.Values{}
	for k, vals := range q {
		if k != "X-Amz-Signature" {
			s.query[k] = vals
		}
	}
	if strings.HasPrefix(s.payloadHash, "STREAMING-") {
		return signed{}, fmt.Errorf("%w: aws-chunked bodies cannot be presigned", ErrUnsupported)
	}
	return s, checkPayloadHash(s.payloadHash)
}

// checkStreaming validates the payload mode of a header-signed request and,
// for trailer modes, the announced trailer.
func checkStreaming(payloadHash, trailer string) error {
	switch payloadHash {
	case StreamingSigned:
		if trailer != "" {
			return fmt.Errorf("%w: x-amz-trailer requires a trailer payload mode", ErrMalformed)
		}
		return nil
	case StreamingSignedTrailer, StreamingUnsignedTrailer:
		if trailer == "" {
			return nil
		}
		if _, ok := checksum.New(trailer); !ok {
			return fmt.Errorf("%w: trailer %q", ErrUnsupported, trailer)
		}
		return nil
	}
	return checkPayloadHash(payloadHash)
}

func parseCredential(c string) (credential, error) {
	parts := strings.Split(c, "/")
	if len(parts) != 5 || parts[4] != terminator || parts[0] == "" {
		return credential{}, fmt.Errorf("%w: credential must be <key>/<date>/<region>/s3/aws4_request", ErrMalformed)
	}
	return credential{accessKeyID: parts[0], date: parts[1], region: parts[2], service: parts[3]}, nil
}

// checkScope validates the date and scope, returning the signing time.
func (v *Verifier) checkScope(s signed) (time.Time, error) {
	t, err := time.Parse(amzDateLayout, s.amzDate)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: missing or invalid X-Amz-Date", ErrMalformed)
	}
	switch {
	case s.cred.date != s.amzDate[:8]:
		return time.Time{}, fmt.Errorf("%w: credential date %q does not match X-Amz-Date", ErrMalformed, s.cred.date)
	case s.cred.region != v.region:
		return time.Time{}, fmt.Errorf("%w: region %q is wrong; expecting %q", ErrMalformed, s.cred.region, v.region)
	case s.cred.service != service:
		return time.Time{}, fmt.Errorf("%w: service %q is wrong; expecting s3", ErrMalformed, s.cred.service)
	}
	return t, nil
}

func checkPayloadHash(p string) error {
	if p == UnsignedPayload {
		return nil
	}
	if strings.HasPrefix(p, "STREAMING-") {
		return fmt.Errorf("%w: payload mode %s", ErrUnsupported, p)
	}
	if b, err := hex.DecodeString(p); err != nil || len(b) != sha256.Size {
		return fmt.Errorf("%w: x-amz-content-sha256 must be a hex SHA-256 or UNSIGNED-PAYLOAD", ErrMalformed)
	}
	return nil
}

// checkSignedHeaders requires "host" and every x-amz-* header present on the
// request to be signed, so nobody can add unsigned instructions (such as
// x-amz-copy-source) to a captured request.
func checkSignedHeaders(r *http.Request, signedHeaders []string) error {
	set := map[string]bool{}
	for _, h := range signedHeaders {
		set[h] = true
	}
	if !set["host"] {
		return fmt.Errorf("%w: the host header must be signed", ErrMalformed)
	}
	for name := range r.Header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-") && !set[lower] {
			return fmt.Errorf("%w: header %s is present but not signed", ErrMalformed, lower)
		}
	}
	return nil
}

func signingKey(secret string, c credential) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), c.date)
	k = hmacSHA256(k, c.region)
	k = hmacSHA256(k, c.service)
	return hmacSHA256(k, terminator)
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func hexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
