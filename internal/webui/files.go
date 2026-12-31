package webui

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gewall/jolang/internal/idle"
	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

const (
	filesPerPage = 200
	// deleteBudget keeps deleting a huge folder within one HTTP request;
	// what is left is reported and can be deleted again.
	deleteBudget = 60 * time.Second
	maxTypeLen   = 255
)

type crumb struct{ Name, URL string }

type fileRow struct {
	Name, Key, URL string // URL opens a folder or downloads a file
	Size           int64
	Modified       time.Time
}

type filesData struct {
	Bucket, Prefix string
	Crumbs         []crumb // folders above the current one
	Here           string  // name of the current folder
	Folders, Files []fileRow
	Next           string // URL of the next page
	Paged          bool   // not on the first page
	MaxSize        int64
}

// filesURL links to a folder; prefix is empty or ends with "/".
func filesURL(bucket, prefix, after string) string {
	q := url.Values{}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if after != "" {
		q.Set("after", after)
	}
	u := bucketPath(bucket) + "/files"
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// requireBucket fails for a bucket that does not exist; the object service
// would list it as empty.
func (u *ui) requireBucket(ctx context.Context, name string) error {
	all, err := u.opts.Buckets.ListAll(ctx)
	if err != nil {
		return err
	}
	for _, b := range all {
		if b.Name == name {
			return nil
		}
	}
	return meta.ErrBucketNotFound
}

func (u *ui) files(q *request) (int, error) {
	bkt, prefix, after := q.r.PathValue("name"), q.r.FormValue("prefix"), q.r.FormValue("after")
	if err := u.requireBucket(q.ctx(), bkt); err != nil {
		return 0, err
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	out, err := u.opts.Objects.List(q.ctx(), object.ListInput{
		Bucket: bkt, Prefix: prefix, Delimiter: "/", After: after, MaxKeys: filesPerPage,
	})
	if err != nil {
		return 0, err
	}
	d := filesData{Bucket: bkt, Prefix: prefix, Here: bkt, Paged: after != "", MaxSize: object.MaxObjectSize}
	if prefix != "" {
		d.Crumbs = append(d.Crumbs, crumb{bkt, filesURL(bkt, "", "")})
		parts := strings.Split(strings.TrimSuffix(prefix, "/"), "/")
		for i, name := range parts[:len(parts)-1] {
			d.Crumbs = append(d.Crumbs, crumb{name, filesURL(bkt, strings.Join(parts[:i+1], "/")+"/", "")})
		}
		d.Here = parts[len(parts)-1]
	}
	for _, p := range out.CommonPrefixes {
		d.Folders = append(d.Folders, fileRow{Name: strings.TrimPrefix(p, prefix), Key: p, URL: filesURL(bkt, p, "")})
	}
	for _, o := range out.Objects {
		name := strings.TrimPrefix(o.Key, prefix)
		if name == "" {
			name = "(folder placeholder)" // an empty object some clients create for a folder
		}
		d.Files = append(d.Files, fileRow{
			Name: name, Key: o.Key, Size: o.Size, Modified: o.Modified,
			URL: bucketPath(bkt) + "/download?" + url.Values{"key": {o.Key}}.Encode(),
		})
	}
	if out.IsTruncated {
		d.Next = filesURL(bkt, prefix, out.NextAfter)
	}
	return u.show(q, "files", page{Title: d.Here, Section: "buckets", Data: d})
}

// upload stores the request body as the object ?key=. The page's script
// asks before replacing a file; this endpoint does not.
func (u *ui) upload(q *request) (int, error) {
	bkt, key := q.r.PathValue("name"), q.r.URL.Query().Get("key")
	q.target = key
	if q.r.ContentLength < 0 {
		return 0, problem{http.StatusLengthRequired, "The upload did not say how large the file is."}
	}
	if err := u.requireBucket(q.ctx(), bkt); err != nil {
		return 0, err
	}
	contentType := q.r.Header.Get("Content-Type")
	if len(contentType) > maxTypeLen {
		contentType = ""
	}
	_, done := idle.Wrap(q.w, q.r, u.opts.BodyIdleTimeout)
	defer done()
	_, err := u.opts.Objects.Put(q.ctx(), object.PutInput{
		Bucket: bkt, Key: key, Body: q.r.Body, Size: q.r.ContentLength,
		Headers: meta.Headers{ContentType: contentType},
	})
	if err != nil {
		if q.ctx().Err() != nil { // the browser went away: nothing to explain
			return 0, object.ErrSizeMismatch
		}
		return 0, err
	}
	q.w.WriteHeader(http.StatusNoContent)
	return http.StatusNoContent, nil
}

// download sends a file, always as an attachment of a neutral type: stored
// content must never be interpreted as a page of this origin. HEAD answers
// whether the file exists.
func (u *ui) download(q *request) (int, error) {
	in := object.GetInput{Bucket: q.r.PathValue("name"), Key: q.r.FormValue("key")}
	read := u.opts.Objects.Get
	if q.r.Method == http.MethodHead {
		read = u.opts.Objects.Head
	}
	out, err := read(q.ctx(), in)
	if err != nil {
		return 0, err
	}
	h := q.w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", attachment(in.Key))
	h.Set("Content-Length", strconv.FormatInt(out.Object.Size, 10))
	if out.Body == nil {
		return http.StatusOK, nil
	}
	defer out.Body.Close()
	u.audit(q.r, http.StatusOK, in.Key)
	w, done := idle.Wrap(q.w, q.r, u.opts.BodyIdleTimeout)
	defer done()
	if _, err := io.Copy(w, out.Body); err != nil {
		// Cut the connection, so the browser reports a failed download
		// instead of keeping a truncated file.
		u.opts.Logger.LogAttrs(q.ctx(), slog.LevelWarn, "web ui download aborted",
			slog.String("bucket", in.Bucket), slog.String("key", in.Key), slog.String("error", err.Error()))
		panic(http.ErrAbortHandler)
	}
	return http.StatusOK, nil
}

func attachment(key string) string {
	name := path.Base(key)
	if v := mime.FormatMediaType("attachment", map[string]string{"filename": name}); v != "" {
		return v
	}
	return "attachment"
}

// deleteFiles deletes the selected files, and everything under the selected
// folders (names ending in "/").
func (u *ui) deleteFiles(q *request) (int, error) {
	bkt := q.r.PathValue("name")
	if err := q.r.ParseForm(); err != nil {
		return 0, problem{http.StatusBadRequest, "Too much was selected at once. Select fewer items."}
	}
	files, folders := q.r.PostForm["file"], q.r.PostForm["folder"]
	q.target = strings.Join(append(append([]string{}, files...), folders...), ", ")
	if len(files)+len(folders) == 0 {
		return 0, problem{http.StatusBadRequest, "Nothing was selected. Tick the files or folders to delete first."}
	}
	if err := u.requireBucket(q.ctx(), bkt); err != nil {
		return 0, err
	}
	back := filesURL(bkt, q.r.PostForm.Get("prefix"), "")
	deleted := 0
	if len(files) > 0 {
		n, err := u.deleteKeys(q.ctx(), bkt, files)
		if err != nil {
			return 0, err
		}
		deleted += n
	}
	deadline := u.opts.Now().Add(deleteBudget)
	for _, folder := range folders {
		if !strings.HasSuffix(folder, "/") {
			return 0, problem{http.StatusBadRequest, "That is not a folder."}
		}
		for {
			out, err := u.opts.Objects.List(q.ctx(), object.ListInput{Bucket: bkt, Prefix: folder, MaxKeys: object.MaxDeleteKeys})
			if err != nil {
				return 0, err
			}
			if len(out.Objects) == 0 {
				break
			}
			if u.opts.Now().After(deadline) {
				return u.done(q, back, fmt.Sprintf("Deleted %d files so far, and there are more. Delete the folder again to continue.", deleted))
			}
			keys := make([]string, len(out.Objects))
			for i, o := range out.Objects {
				keys[i] = o.Key
			}
			n, err := u.deleteKeys(q.ctx(), bkt, keys)
			if err != nil {
				return 0, err
			}
			deleted += n
		}
	}
	return u.done(q, back, plural(deleted, "file", "files")+" deleted.")
}

func (u *ui) deleteKeys(ctx context.Context, bkt string, keys []string) (int, error) {
	results, err := u.opts.Objects.DeleteMany(ctx, bkt, keys)
	if err != nil {
		return 0, err
	}
	for _, r := range results {
		if r.Err != nil {
			return 0, r.Err
		}
	}
	return len(results), nil
}
