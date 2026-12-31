package s3api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/gewall/jolang/internal/auth"
	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

// authenticator verifies who signed a request.
type authenticator interface {
	Verify(r *http.Request) (auth.Identity, error)
}

// bucketService is what the adapter needs from the bucket rules.
type bucketService interface {
	Create(ctx context.Context, c bucket.Caller, name string) error
	Delete(ctx context.Context, c bucket.Caller, name string) error
	Authorize(ctx context.Context, c bucket.Caller, name string, need meta.Permission) (meta.Bucket, error)
	List(ctx context.Context, c bucket.Caller) ([]meta.Bucket, error)
}

// objectService is what the adapter needs from the object rules.
type objectService interface {
	Put(ctx context.Context, in object.PutInput) (meta.Object, error)
	Get(ctx context.Context, in object.GetInput) (object.GetOutput, error)
	Head(ctx context.Context, in object.GetInput) (object.GetOutput, error)
	Delete(ctx context.Context, bucket, key string) error
	DeleteMany(ctx context.Context, bucket string, keys []string) ([]object.DeleteResult, error)
	List(ctx context.Context, in object.ListInput) (object.ListOutput, error)

	CreateUpload(ctx context.Context, in object.CreateUploadInput) (meta.Upload, error)
	UploadPart(ctx context.Context, in object.UploadPartInput) (meta.Part, error)
	CompleteUpload(ctx context.Context, in object.CompleteInput) (meta.Object, error)
	AbortUpload(ctx context.Context, bucket, key, uploadID string) error
	ListParts(ctx context.Context, in object.ListPartsInput) (object.ListPartsOutput, error)
	ListUploads(ctx context.Context, in object.ListUploadsInput) (object.ListUploadsOutput, error)

	copier
}

// Options configures NewHandler. Zero fields select defaults; without
// Auth, Buckets and Objects every operation answers NotImplemented.
type Options struct {
	// Logger receives access logs, panics and internal errors. Nil discards them.
	Logger *slog.Logger
	// NewRequestID generates the x-amz-request-id of each request.
	NewRequestID func() string
	// Now is the clock used for request durations.
	Now func() time.Time
	// Region is reported by GetBucketLocation and HeadBucket.
	Region string
	// RootDomain enables virtual-host style requests (bucket.RootDomain).
	// Empty means path-style only.
	RootDomain string
	// RateLimit, when set, is asked once per authenticated request.
	RateLimit rateLimiter
	// MaxInFlight caps authenticated requests served at once, each of which
	// may hold a block in memory; more get SlowDown. Zero means no cap.
	MaxInFlight int
	// BodyIdleTimeout cuts a request or response body that makes no
	// progress for this long. Zero disables it.
	BodyIdleTimeout time.Duration
	// Observer, when set, receives one observation per request.
	Observer requestObserver
	// SandboxObjects makes browsers treat every response as an isolated,
	// script-less document. Needed when the web UI shares the domain: a
	// stored HTML file would otherwise run with the operator's session.
	SandboxObjects bool

	Auth    authenticator
	Buckets bucketService
	Objects objectService
}

func (o Options) withDefaults() Options {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.NewRequestID == nil {
		o.NewRequestID = newRequestID
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// rateLimiter decides whether an access key may make another request.
type rateLimiter interface {
	Allow(accessKeyID string) bool
}

// call is one authenticated request on its way through an operation.
type call struct {
	w      http.ResponseWriter
	r      *http.Request
	route  Route
	caller bucket.Caller
}

func (c *call) ctx() context.Context { return c.r.Context() }

// opFunc handles one resolved operation. A returned error is rendered as an
// S3 error response, so a handler writes only on success.
type opFunc func(c *call) error

// api dispatches resolved, authenticated requests to the handler registered
// for their operation. New operations are added to ops; dispatch never changes.
type api struct {
	ops        map[Operation]opFunc
	auth       authenticator
	buckets    bucketService
	objects    objectService
	region     string
	rootDomain string
	limit      rateLimiter
	inFlight   chan struct{} // nil when uncapped
	logger     *slog.Logger
}

// NewHandler returns the S3 API handler.
func NewHandler(opts Options) http.Handler {
	opts = opts.withDefaults()
	a := &api{
		ops:        map[Operation]opFunc{},
		auth:       opts.Auth,
		buckets:    opts.Buckets,
		objects:    opts.Objects,
		region:     opts.Region,
		rootDomain: opts.RootDomain,
		limit:      opts.RateLimit,
		logger:     opts.Logger,
	}
	if opts.MaxInFlight > 0 {
		a.inFlight = make(chan struct{}, opts.MaxInFlight)
	}
	if a.auth != nil && a.buckets != nil && a.objects != nil {
		a.registerOps()
	}
	return wrap(a, opts)
}

func (a *api) registerOps() {
	a.ops[OpListBuckets] = a.listBuckets
	a.ops[OpCreateBucket] = a.createBucket
	a.ops[OpHeadBucket] = a.headBucket
	a.ops[OpDeleteBucket] = a.deleteBucket
	a.ops[OpGetBucketLocation] = a.getBucketLocation
	a.ops[OpListObjects] = a.listObjectsV1
	a.ops[OpListObjectsV2] = a.listObjectsV2
	a.ops[OpDeleteObjects] = a.deleteObjects
	a.ops[OpPutObject] = a.putObject
	a.ops[OpGetObject] = a.getObject
	a.ops[OpHeadObject] = a.headObject
	a.ops[OpDeleteObject] = a.deleteObject
	a.ops[OpCreateMultipartUpload] = a.createMultipartUpload
	a.ops[OpUploadPart] = a.uploadPart
	a.ops[OpCompleteMultipartUpload] = a.completeMultipartUpload
	a.ops[OpAbortMultipartUpload] = a.abortMultipartUpload
	a.ops[OpListParts] = a.listParts
	a.ops[OpListMultipartUploads] = a.listMultipartUploads
	a.ops[OpCopyObject] = a.copyObject
	a.ops[OpUploadPartCopy] = a.uploadPartCopy
}

// wrap applies the middleware every S3 request goes through, outermost first.
func wrap(h http.Handler, opts Options) http.Handler {
	opts = opts.withDefaults()
	return chain(h,
		withRequestID(opts.NewRequestID),
		withAccessLog(opts.Logger, opts.Now, func(r *http.Request) Route { return ResolveHost(r, opts.RootDomain) }, opts.Observer),
		withRecover(opts.Logger),
		withIdleTimeouts(opts.BodyIdleTimeout),
		withSandbox(opts.SandboxObjects),
	)
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rt := ResolveHost(r, a.rootDomain)
	fn, ok := a.ops[rt.Op]
	if !ok {
		writeError(w, r, ErrNotImplemented)
		return
	}
	id, err := a.auth.Verify(r)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	setAccessKey(r.Context(), id.AccessKeyID)
	if a.limit != nil && !a.limit.Allow(id.AccessKeyID) {
		writeError(w, r, ErrSlowDown)
		return
	}
	if a.inFlight != nil {
		select {
		case a.inFlight <- struct{}{}:
			defer func() { <-a.inFlight }()
		default:
			writeError(w, r, ErrSlowDown)
			return
		}
	}
	// The body is only trusted once its signed hash checked out at EOF.
	r.Body = readCloser{Reader: id.VerifyBody(r.Body), Closer: r.Body}
	c := &call{
		w: w, r: r, route: rt,
		caller: bucket.Caller{AccessKeyID: id.AccessKeyID, CanCreateBucket: id.CanCreateBucket},
	}
	if err := fn(c); err != nil {
		a.fail(w, r, err)
	}
}

// fail renders err as an S3 error. Errors without an S3 meaning are logged
// in full and reach the client as a bare InternalError.
func (a *api) fail(w http.ResponseWriter, r *http.Request, err error) {
	s3err, known := toS3Error(err)
	if !known {
		a.logger.LogAttrs(r.Context(), slog.LevelError, "internal error",
			slog.String("request_id", RequestID(r.Context())),
			slog.String("error", err.Error()),
		)
	}
	writeError(w, r, s3err)
}

type readCloser struct {
	io.Reader
	io.Closer
}
