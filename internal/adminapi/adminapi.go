// Package adminapi is the HTTP adapter for operators: access keys, buckets,
// grants and maintenance, plus health and metrics. It listens apart from the
// S3 API and requires a bearer token for everything under /v1.
package adminapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/keys"
	"github.com/gewall/jolang/internal/maintenance"
	"github.com/gewall/jolang/internal/meta"
)

type keyService interface {
	Create(ctx context.Context, name string, canCreateBucket bool) (keys.Credentials, error)
	Get(ctx context.Context, id string) (meta.AccessKey, error)
	List(ctx context.Context) ([]meta.AccessKey, error)
	Delete(ctx context.Context, id string) error
}

type bucketService interface {
	Create(ctx context.Context, c bucket.Caller, name string) error
	ListAll(ctx context.Context) ([]meta.Bucket, error)
	Grant(ctx context.Context, name, accessKeyID string, p meta.Permission) error
}

type maintainer interface {
	CollectGarbage(ctx context.Context, sweep bool) (maintenance.GCReport, error)
	Scrub(ctx context.Context) (maintenance.ScrubReport, error)
	Snapshot(ctx context.Context) (maintenance.SnapshotReport, error)
	Status() maintenance.Status
}

// Options wires the Admin API.
type Options struct {
	// TokenSHA256 is the hex SHA-256 of the admin token. Empty disables /v1.
	TokenSHA256 string
	Keys        keyService
	Buckets     bucketService
	Maintenance maintainer
	// Stats returns record counts for /v1/status; nil leaves them out.
	Stats   func(context.Context) (any, error)
	Metrics http.Handler
	Version string
	Logger  *slog.Logger
	Now     func() time.Time
}

type api struct {
	opts      Options
	tokenHash []byte
	started   time.Time
}

// HashToken returns the hex SHA-256 to configure for token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// NewHandler returns the Admin API handler.
func NewHandler(opts Options) http.Handler {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	a := &api{opts: opts, started: opts.Now()}
	if h, err := hex.DecodeString(opts.TokenSHA256); err == nil && len(h) == sha256.Size {
		a.tokenHash = h
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	if opts.Metrics != nil {
		mux.Handle("GET /metrics", opts.Metrics)
	}
	v1 := map[string]func(http.ResponseWriter, *http.Request) error{
		"GET /v1/status":                         a.status,
		"POST /v1/keys":                          a.createKey,
		"GET /v1/keys":                           a.listKeys,
		"DELETE /v1/keys/{id}":                   a.deleteKey,
		"POST /v1/buckets":                       a.createBucket,
		"GET /v1/buckets":                        a.listBuckets,
		"PUT /v1/buckets/{name}/grants/{key}":    a.putGrant,
		"DELETE /v1/buckets/{name}/grants/{key}": a.deleteGrant,
		"POST /v1/maintenance/gc":                a.gc,
		"POST /v1/maintenance/scrub":             a.scrub,
		"POST /v1/maintenance/snapshot":          a.snapshot,
	}
	for pattern, fn := range v1 {
		mux.Handle(pattern, a.authenticated(fn))
	}
	return mux
}

// apiError is an error with an HTTP status and a stable code.
type apiError struct {
	status int
	code   string
	msg    string
}

func (e apiError) Error() string { return e.msg }

func badRequest(msg string) error { return apiError{http.StatusBadRequest, "BadRequest", msg} }

// errorStatus maps domain errors to HTTP statuses.
var errorStatus = []struct {
	err    error
	status int
	code   string
}{
	{meta.ErrKeyNotFound, http.StatusNotFound, "KeyNotFound"},
	{meta.ErrBucketNotFound, http.StatusNotFound, "BucketNotFound"},
	{bucket.ErrInvalidName, http.StatusBadRequest, "InvalidBucketName"},
	{keys.ErrInvalidName, http.StatusBadRequest, "InvalidKeyName"},
	{bucket.ErrInvalidPermission, http.StatusBadRequest, "InvalidPermission"},
	{bucket.ErrAlreadyOwnedByYou, http.StatusConflict, "BucketExists"},
	{bucket.ErrAlreadyExists, http.StatusConflict, "BucketExists"},
}

// authenticated checks the bearer token in constant time, runs fn, renders
// its error, and writes an audit line for every call.
func (a *api) authenticated(fn func(http.ResponseWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, err := a.check(r)
		if err == nil {
			sw := &statusWriter{ResponseWriter: w}
			err = fn(sw, r)
			status = sw.status
		}
		if err != nil {
			status = a.writeError(w, r, err)
		}
		a.opts.Logger.LogAttrs(r.Context(), slog.LevelInfo, "admin",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", status),
			slog.String("remote", r.RemoteAddr),
		)
	})
}

func (a *api) check(r *http.Request) (int, error) {
	if a.tokenHash == nil {
		return http.StatusForbidden, apiError{http.StatusForbidden, "AdminDisabled",
			"the admin API is disabled: set admin_api.token_sha256 (see `jolang admin-token`)"}
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	sum := sha256.Sum256([]byte(token))
	if !ok || subtle.ConstantTimeCompare(sum[:], a.tokenHash) != 1 {
		return http.StatusUnauthorized, apiError{http.StatusUnauthorized, "Unauthorized", "missing or wrong admin token"}
	}
	return 0, nil
}

func (a *api) writeError(w http.ResponseWriter, r *http.Request, err error) int {
	var ae apiError
	if !errors.As(err, &ae) {
		ae = apiError{http.StatusInternalServerError, "InternalError", "internal error"}
		for _, m := range errorStatus {
			if errors.Is(err, m.err) {
				ae = apiError{m.status, m.code, err.Error()}
				break
			}
		}
		if ae.status == http.StatusInternalServerError {
			a.opts.Logger.LogAttrs(r.Context(), slog.LevelError, "admin internal error", slog.String("error", err.Error()))
		}
	}
	if ae.status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="jolang"`)
	}
	writeJSON(w, ae.status, map[string]string{"code": ae.code, "error": ae.msg})
	return ae.status
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// readJSON decodes a small JSON body, rejecting unknown fields.
func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return badRequest("invalid JSON body: " + err.Error())
	}
	return nil
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (a *api) status(w http.ResponseWriter, r *http.Request) error {
	resp := map[string]any{
		"version":     a.opts.Version,
		"uptime":      a.opts.Now().Sub(a.started).Round(time.Second).String(),
		"maintenance": a.opts.Maintenance.Status(),
	}
	if a.opts.Stats != nil {
		st, err := a.opts.Stats(r.Context())
		if err != nil {
			return err
		}
		resp["stats"] = st
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

type keyJSON struct {
	ID              string    `json:"access_key_id"`
	Name            string    `json:"name"`
	CanCreateBucket bool      `json:"can_create_bucket"`
	CreatedAt       time.Time `json:"created_at"`
}

func (a *api) createKey(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Name            string `json:"name"`
		CanCreateBucket bool   `json:"can_create_bucket"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	c, err := a.opts.Keys.Create(r.Context(), req.Name, req.CanCreateBucket)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, map[string]string{
		"access_key_id": c.AccessKeyID, "secret_access_key": c.SecretAccessKey,
	})
	return nil
}

func (a *api) listKeys(w http.ResponseWriter, r *http.Request) error {
	all, err := a.opts.Keys.List(r.Context())
	if err != nil {
		return err
	}
	out := make([]keyJSON, len(all))
	for i, k := range all {
		out[i] = keyJSON{ID: k.ID, Name: k.Name, CanCreateBucket: k.CanCreateBucket, CreatedAt: k.CreatedAt}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (a *api) deleteKey(w http.ResponseWriter, r *http.Request) error {
	if err := a.opts.Keys.Delete(r.Context(), r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

type grantJSON struct {
	Read  bool `json:"read"`
	Write bool `json:"write"`
	Owner bool `json:"owner"`
}

func (g grantJSON) permission() meta.Permission {
	var p meta.Permission
	if g.Read {
		p |= meta.PermRead
	}
	if g.Write {
		p |= meta.PermWrite
	}
	if g.Owner {
		p |= meta.PermOwner
	}
	return p
}

func grantOf(p meta.Permission) grantJSON {
	return grantJSON{Read: p.Has(meta.PermRead), Write: p.Has(meta.PermWrite), Owner: p.Has(meta.PermOwner)}
}

func (a *api) createBucket(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Name  string `json:"name"`
		Owner string `json:"owner"`
	}
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if _, err := a.opts.Keys.Get(r.Context(), req.Owner); err != nil {
		return err
	}
	if err := a.opts.Buckets.Create(r.Context(), bucket.Caller{AccessKeyID: req.Owner, CanCreateBucket: true}, req.Name); err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, map[string]string{"name": req.Name, "owner": req.Owner})
	return nil
}

func (a *api) listBuckets(w http.ResponseWriter, r *http.Request) error {
	all, err := a.opts.Buckets.ListAll(r.Context())
	if err != nil {
		return err
	}
	type bucketJSON struct {
		Name      string               `json:"name"`
		CreatedAt time.Time            `json:"created_at"`
		Grants    map[string]grantJSON `json:"grants"`
	}
	out := make([]bucketJSON, len(all))
	for i, b := range all {
		grants := make(map[string]grantJSON, len(b.Grants))
		for k, p := range b.Grants {
			grants[k] = grantOf(p)
		}
		out[i] = bucketJSON{Name: b.Name, CreatedAt: b.CreatedAt, Grants: grants}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (a *api) putGrant(w http.ResponseWriter, r *http.Request) error {
	var g grantJSON
	if err := readJSON(r, &g); err != nil {
		return err
	}
	if g.permission() == 0 {
		return badRequest("grant at least one of read, write, owner; DELETE the grant to revoke it")
	}
	key := r.PathValue("key")
	if _, err := a.opts.Keys.Get(r.Context(), key); err != nil {
		return err
	}
	if err := a.opts.Buckets.Grant(r.Context(), r.PathValue("name"), key, g.permission()); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, g)
	return nil
}

func (a *api) deleteGrant(w http.ResponseWriter, r *http.Request) error {
	if err := a.opts.Buckets.Grant(r.Context(), r.PathValue("name"), r.PathValue("key"), 0); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (a *api) gc(w http.ResponseWriter, r *http.Request) error {
	report, err := a.opts.Maintenance.CollectGarbage(r.Context(), r.URL.Query().Get("sweep") == "true")
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, report)
	return nil
}

func (a *api) scrub(w http.ResponseWriter, r *http.Request) error {
	report, err := a.opts.Maintenance.Scrub(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, report)
	return nil
}

func (a *api) snapshot(w http.ResponseWriter, r *http.Request) error {
	report, err := a.opts.Maintenance.Snapshot(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, report)
	return nil
}
