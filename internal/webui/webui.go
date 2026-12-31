// Package webui is the browser interface for the operator: files, buckets,
// access keys, grants and maintenance, under /ui/. Pages are rendered on the
// server and work without JavaScript, except uploads; htmx adds in-place
// navigation, confirmations and live status.
//
// It may share a domain with the S3 API, so it must never trust "same
// origin" alone: scripts and styles need a per-response nonce, and the S3
// API sandboxes stored content (s3api.Options.SandboxObjects).
package webui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/diskspace"
	"github.com/gewall/jolang/internal/keys"
	"github.com/gewall/jolang/internal/maintenance"
	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

type keyService interface {
	Create(ctx context.Context, name string, canCreateBucket bool) (keys.Credentials, error)
	Get(ctx context.Context, id string) (meta.AccessKey, error)
	List(ctx context.Context) ([]meta.AccessKey, error)
	Delete(ctx context.Context, id string) error
}

type bucketService interface {
	Create(ctx context.Context, c bucket.Caller, name string) error
	Remove(ctx context.Context, name string) error
	ListAll(ctx context.Context) ([]meta.Bucket, error)
	Grant(ctx context.Context, name, accessKeyID string, p meta.Permission) error
}

type objectService interface {
	List(ctx context.Context, in object.ListInput) (object.ListOutput, error)
	Head(ctx context.Context, in object.GetInput) (object.GetOutput, error)
	Get(ctx context.Context, in object.GetInput) (object.GetOutput, error)
	Put(ctx context.Context, in object.PutInput) (meta.Object, error)
	DeleteMany(ctx context.Context, bucket string, keys []string) ([]object.DeleteResult, error)
}

type maintainer interface {
	Trigger(job string) error
	Status() maintenance.Status
}

// Counts are the record counts shown on the overview.
type Counts struct{ Buckets, Keys, Objects, Uploads, Blocks, GCQueue int }

// Options wires the web UI.
type Options struct {
	// TokenSHA256 is the hex SHA-256 of the admin token that signs in.
	TokenSHA256 string
	Keys        keyService
	Buckets     bucketService
	Objects     objectService
	Maintenance maintainer
	Counts      func(context.Context) (Counts, error)
	// S3URL and Region go into client setup instructions.
	S3URL, Region string
	Version       string
	// BodyIdleTimeout cuts an upload or download that makes no progress for
	// this long. Zero disables it.
	BodyIdleTimeout time.Duration
	Logger          *slog.Logger
	Now             func() time.Time
}

const (
	cookieName  = "jolang_session"
	maxFormSize = 1 << 20 // fits a page of selected file names
	formTimeout = 30 * time.Second
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed assets
var assetFS embed.FS

type ui struct {
	opts      Options
	tokenHash []byte
	sessions  *sessions
	logins    *loginLimiter
	pages     map[string]*template.Template
	assetHash string
}

// NewHandler returns the web UI handler. It serves /ui/ and redirects /.
func NewHandler(opts Options) http.Handler {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	u := &ui{opts: opts, sessions: newSessions(opts.Now), logins: newLoginLimiter(opts.Now)}
	if h, err := hex.DecodeString(opts.TokenSHA256); err == nil && len(h) == sha256.Size {
		u.tokenHash = h
	}
	u.pages = parsePages()
	u.assetHash = hashAssets()

	mux := http.NewServeMux()
	mux.Handle("GET /{$}", http.RedirectHandler("/ui/", http.StatusSeeOther))
	mux.Handle("GET /ui/assets/", u.assets())
	mux.HandleFunc("GET /ui/login", u.loginPage)
	mux.HandleFunc("POST /ui/login", u.login)
	for pattern, fn := range map[string]handlerFunc{
		"GET /ui/{$}":                          u.overview,
		"GET /ui/status":                       u.status,
		"POST /ui/logout":                      u.logout,
		"GET /ui/buckets":                      u.listBuckets,
		"POST /ui/buckets":                     u.createBucket,
		"GET /ui/buckets/{name}":               u.showBucket,
		"POST /ui/buckets/{name}/delete":       u.deleteBucket,
		"POST /ui/buckets/{name}/grants":       u.setGrant,
		"GET /ui/buckets/{name}/files":         u.files,
		"PUT /ui/buckets/{name}/files":         u.upload,
		"GET /ui/buckets/{name}/download":      u.download,
		"POST /ui/buckets/{name}/files/delete": u.deleteFiles,
		"GET /ui/keys":                         u.listKeys,
		"POST /ui/keys":                        u.createKey,
		"POST /ui/keys/{id}/delete":            u.deleteKey,
		"GET /ui/maintenance":                  u.maintenance,
		"POST /ui/maintenance/{job}":           u.runJob,
		"GET /ui/":                             u.notFound,
	} {
		mux.Handle(pattern, u.signedIn(fn))
	}
	// Rejects cross-origin POSTs, on top of the SameSite cookie.
	return u.protect(http.NewCrossOriginProtection().Handler(mux))
}

func hashAssets() string {
	h := sha256.New()
	_ = fs.WalkDir(assetFS, "assets", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := assetFS.ReadFile(p)
			h.Write(b)
		}
		return err
	})
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func (u *ui) assets() http.Handler {
	sub, err := fs.Sub(assetFS, "assets")
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	files := http.StripPrefix("/ui/assets/", http.FileServerFS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") { // no directory listing
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("v") == u.assetHash {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		files.ServeHTTP(w, r)
	})
}

type nonceKey struct{}

// protect sets the security headers of every response and caps form bodies.
func (u *ui) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce := rand.Text()
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; style-src 'nonce-"+nonce+
			"'; font-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if isHTTPS(r) {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if r.Method == http.MethodPost {
			// Forms are small: a client that trickles one is cut off.
			// Uploads (PUT) are bounded by their handler instead.
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(formTimeout))
			r.Body = http.MaxBytesReader(w, r.Body, maxFormSize)
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), nonceKey{}, nonce)))
	})
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

// request is one signed-in request.
type request struct {
	w         http.ResponseWriter
	r         *http.Request
	sessionID string
	target    string // the file or files acted on, for the audit trail
}

func (q *request) ctx() context.Context { return q.r.Context() }

// handlerFunc handles a signed-in request and returns the response status.
// An error is rendered as an error page.
type handlerFunc func(q *request) (int, error)

func (u *ui) signedIn(fn handlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		if err != nil || !u.sessions.touch(c.Value, r.URL.Path != "/ui/status") {
			u.toLogin(w, r)
			return
		}
		q := &request{w: w, r: r, sessionID: c.Value}
		status, err := fn(q)
		if err != nil {
			status = u.fail(r.Context(), q, err)
		}
		if r.Method == http.MethodPost || r.Method == http.MethodPut { // every change
			u.audit(r, status, q.target)
		}
	})
}

func (u *ui) audit(r *http.Request, status int, target string) {
	attrs := []slog.Attr{
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.Int("status", status),
		slog.String("client", clientAddr(r)),
	}
	if target != "" {
		attrs = append(attrs, slog.String("target", target))
	}
	u.opts.Logger.LogAttrs(r.Context(), slog.LevelInfo, "web ui", attrs...)
}

// toLogin sends the browser to the sign-in page. Background requests cannot
// follow that, so htmx is told to navigate and an upload gets the status.
func (u *ui) toLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut {
		http.Error(w, "You are signed out. Sign in and upload again.", http.StatusUnauthorized)
		return
	}
	if r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-Boosted") == "" {
		w.Header().Set("HX-Redirect", "/ui/login")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
}

func (u *ui) loginPage(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil && u.sessions.touch(c.Value, true) {
		http.Redirect(w, r, "/ui/", http.StatusSeeOther)
		return
	}
	u.renderLogin(w, r, http.StatusOK, "")
}

func (u *ui) renderLogin(w http.ResponseWriter, r *http.Request, status int, problem string) {
	u.render(w, r, status, "login", page{Title: "Sign in", Problem: problem})
}

func (u *ui) login(w http.ResponseWriter, r *http.Request) {
	client := clientAddr(r)
	if u.logins.blocked(client) {
		u.audit(r, http.StatusTooManyRequests, "")
		u.renderLogin(w, r, http.StatusTooManyRequests, "Too many wrong tokens. Try again in 10 minutes.")
		return
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(r.PostFormValue("token"))))
	if u.tokenHash == nil || subtle.ConstantTimeCompare(sum[:], u.tokenHash) != 1 {
		u.logins.fail(client)
		u.audit(r, http.StatusUnauthorized, "")
		u.renderLogin(w, r, http.StatusUnauthorized, "That token is not valid. Check that you copied all of it.")
		return
	}
	u.setCookie(w, r, u.sessions.create(), int(maxAge.Seconds()))
	u.audit(r, http.StatusSeeOther, "")
	http.Redirect(w, r, "/ui/", http.StatusSeeOther)
}

func (u *ui) setCookie(w http.ResponseWriter, r *http.Request, value string, age int) {
	// Secure is left out only over plain HTTP, that is on localhost or
	// through an SSH tunnel.
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- see above.
		Name: cookieName, Value: value, Path: "/ui/", MaxAge: age,
		HttpOnly: true, Secure: isHTTPS(r), SameSite: http.SameSiteStrictMode,
	})
}

func (u *ui) logout(q *request) (int, error) {
	u.sessions.end(q.sessionID)
	u.setCookie(q.w, q.r, "", -1)
	http.Redirect(q.w, q.r, "/ui/login", http.StatusSeeOther)
	return http.StatusSeeOther, nil
}

// problem is an error the operator can act on, with its HTTP status.
type problem struct {
	status int
	msg    string
}

func (p problem) Error() string { return p.msg }

// known maps service errors to what the operator reads.
var known = []struct {
	err error
	problem
}{
	{meta.ErrKeyNotFound, problem{http.StatusNotFound, "That access key does not exist. It may have been deleted."}},
	{meta.ErrBucketNotFound, problem{http.StatusNotFound, "That bucket does not exist. It may have been deleted."}},
	{meta.ErrBucketNotEmpty, problem{http.StatusConflict, "The bucket still holds objects or unfinished uploads. Empty it first, then delete it."}},
	{bucket.ErrInvalidName, problem{http.StatusBadRequest, "Bucket names are 3 to 63 lowercase letters, digits, dots or hyphens, and start and end with a letter or digit."}},
	{bucket.ErrAlreadyOwnedByYou, problem{http.StatusConflict, "A bucket with that name already exists."}},
	{bucket.ErrAlreadyExists, problem{http.StatusConflict, "A bucket with that name already exists."}},
	{meta.ErrObjectNotFound, problem{http.StatusNotFound, "That file does not exist. It may have been deleted."}},
	{object.ErrKeyTooLong, problem{http.StatusBadRequest, "The file name with its folders is too long: the limit is 1024 bytes."}},
	{object.ErrInvalidKey, problem{http.StatusBadRequest, "That file name cannot be used."}},
	{object.ErrEntityTooLarge, problem{http.StatusRequestEntityTooLarge, "The file is larger than 5 GiB. Upload it with an S3 client, which sends it in parts."}},
	{object.ErrSizeMismatch, problem{http.StatusBadRequest, "The upload was cut short. Nothing was stored."}},
	{diskspace.ErrLow, problem{http.StatusInsufficientStorage, "The server is almost out of disk space. Delete files or add space, then upload again."}},
	{maintenance.ErrBusy, problem{http.StatusConflict, "Another job is still running. Wait for it to finish."}},
	{maintenance.ErrUnknownJob, problem{http.StatusNotFound, "There is no such job."}},
}

func (u *ui) explain(ctx context.Context, err error) problem {
	var p problem
	if errors.As(err, &p) {
		return p
	}
	if errors.Is(err, keys.ErrInvalidName) {
		return problem{http.StatusBadRequest, "That key name cannot be used: " + err.Error() + "."}
	}
	for _, k := range known {
		if errors.Is(err, k.err) {
			return k.problem
		}
	}
	u.opts.Logger.LogAttrs(ctx, slog.LevelError, "web ui internal error", slog.String("error", err.Error()))
	return problem{http.StatusInternalServerError, "Something failed on the server. The server log has the details."}
}

func (u *ui) fail(ctx context.Context, q *request, err error) int {
	p := u.explain(ctx, err)
	if q.r.Method == http.MethodPut { // read by the upload script
		http.Error(q.w, p.msg, p.status)
		return p.status
	}
	section, _, _ := strings.Cut(strings.TrimPrefix(q.r.URL.Path, "/ui/"), "/")
	if section != "buckets" && section != "keys" && section != "maintenance" {
		section = ""
	}
	return u.render(q.w, q.r, p.status, "error", page{Title: "Not done", Section: section, SignedIn: true, Problem: p.msg})
}

func (u *ui) notFound(*request) (int, error) {
	return 0, problem{http.StatusNotFound, "There is no such page."}
}

// page is what every template receives; Data is specific to the page.
type page struct {
	Title    string
	Section  string // the current navigation entry
	SignedIn bool
	Notice   string // outcome of the previous action
	Problem  string
	Data     any

	Nonce, Assets, Version string
}

// show renders a page for a signed-in operator.
func (u *ui) show(q *request, name string, p page) (int, error) {
	p.SignedIn = true
	p.Notice = u.sessions.takeFlash(q.sessionID)
	return u.render(q.w, q.r, http.StatusOK, name, p), nil
}

// done finishes a change: it redirects, so reloading does not repeat it,
// and shows msg on the next page.
func (u *ui) done(q *request, to, msg string) (int, error) {
	u.sessions.setFlash(q.sessionID, msg)
	http.Redirect(q.w, q.r, to, http.StatusSeeOther)
	return http.StatusSeeOther, nil
}

func (u *ui) render(w http.ResponseWriter, r *http.Request, status int, name string, p page) int {
	p.Nonce, _ = r.Context().Value(nonceKey{}).(string)
	p.Assets, p.Version = u.assetHash, u.opts.Version
	var buf bytes.Buffer
	tmpl, block := u.pages[name], "layout"
	if name == "status" {
		tmpl, block = u.pages["maintenance"], "status"
	}
	if err := tmpl.ExecuteTemplate(&buf, block, p); err != nil {
		u.opts.Logger.LogAttrs(r.Context(), slog.LevelError, "render page", slog.String("page", name), slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
	return status
}
