package webui

import (
	"context"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/keys"
	"github.com/gewall/jolang/internal/maintenance"
	"github.com/gewall/jolang/internal/meta"
)

func parsePages() map[string]*template.Template {
	funcs := template.FuncMap{
		"bytes":  formatBytes,
		"time":   func(t time.Time) string { return t.UTC().Format("2 Jan 2006, 15:04 UTC") },
		"plural": plural,
		"base":   filepath.Base,
	}
	layout := template.Must(template.New("").Funcs(funcs).ParseFS(templateFS, "templates/layout.html"))
	pages := map[string]*template.Template{}
	for _, name := range []string{"login", "error", "overview", "files", "buckets", "bucket", "keys", "key-created", "maintenance"} {
		pages[name] = template.Must(template.Must(layout.Clone()).ParseFS(templateFS, "templates/"+name+".html"))
	}
	return pages
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func formatBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v, units := float64(n)/1024, []string{"KiB", "MiB", "GiB", "TiB"}
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

type overviewData struct {
	Counts  Counts
	Status  maintenance.Status
	Damaged int
}

func (u *ui) overview(q *request) (int, error) {
	counts, err := u.opts.Counts(q.ctx())
	if err != nil {
		return 0, err
	}
	d := overviewData{Counts: counts, Status: u.opts.Maintenance.Status()}
	if s := d.Status.LastScrub; s != nil {
		d.Damaged = len(s.Corrupt) + len(s.Missing)
	}
	return u.show(q, "overview", page{Title: "Overview", Section: "overview", Data: d})
}

func (u *ui) maintenance(q *request) (int, error) {
	return u.show(q, "maintenance", page{Title: "Maintenance", Section: "maintenance", Data: u.opts.Maintenance.Status()})
}

// status renders only the job results, which the page polls during a job.
func (u *ui) status(q *request) (int, error) {
	return u.render(q.w, q.r, http.StatusOK, "status", page{Data: u.opts.Maintenance.Status()}), nil
}

func (u *ui) runJob(q *request) (int, error) {
	if err := u.opts.Maintenance.Trigger(q.r.PathValue("job")); err != nil {
		return 0, err
	}
	return u.done(q, "/ui/maintenance", "")
}

type access struct {
	Key                meta.AccessKey
	Read, Write, Owner bool
}

func (a access) Any() bool { return a.Read || a.Write || a.Owner }

func accessOf(k meta.AccessKey, b meta.Bucket) access {
	p := b.Grants[k.ID]
	return access{Key: k, Read: p.Has(meta.PermRead), Write: p.Has(meta.PermWrite), Owner: p.Has(meta.PermOwner)}
}

type bucketRow struct {
	meta.Bucket
	Access []access // keys that hold a grant
}

type bucketsData struct {
	Buckets []bucketRow
	Keys    []meta.AccessKey
}

func (u *ui) listBuckets(q *request) (int, error) {
	all, ks, err := u.load(q.ctx())
	if err != nil {
		return 0, err
	}
	d := bucketsData{Keys: ks}
	for _, b := range all {
		row := bucketRow{Bucket: b}
		for _, k := range ks {
			if a := accessOf(k, b); a.Any() {
				row.Access = append(row.Access, a)
			}
		}
		d.Buckets = append(d.Buckets, row)
	}
	return u.show(q, "buckets", page{Title: "Buckets", Section: "buckets", Data: d})
}

func (u *ui) load(ctx context.Context) ([]meta.Bucket, []meta.AccessKey, error) {
	all, err := u.opts.Buckets.ListAll(ctx)
	if err != nil {
		return nil, nil, err
	}
	ks, err := u.opts.Keys.List(ctx)
	return all, ks, err
}

func (u *ui) createBucket(q *request) (int, error) {
	name, owner := strings.TrimSpace(q.r.PostFormValue("name")), q.r.PostFormValue("owner")
	if _, err := u.opts.Keys.Get(q.ctx(), owner); err != nil {
		return 0, err
	}
	if err := u.opts.Buckets.Create(q.ctx(), bucket.Caller{AccessKeyID: owner, CanCreateBucket: true}, name); err != nil {
		return 0, err
	}
	return u.done(q, bucketPath(name), "Bucket created.")
}

func bucketPath(name string) string { return "/ui/buckets/" + url.PathEscape(name) }

type bucketData struct {
	Bucket meta.Bucket
	Access []access // every key, granted or not
}

func (u *ui) showBucket(q *request) (int, error) {
	all, ks, err := u.load(q.ctx())
	if err != nil {
		return 0, err
	}
	i := slices.IndexFunc(all, func(b meta.Bucket) bool { return b.Name == q.r.PathValue("name") })
	if i < 0 {
		return 0, meta.ErrBucketNotFound
	}
	d := bucketData{Bucket: all[i]}
	for _, k := range ks {
		d.Access = append(d.Access, accessOf(k, all[i]))
	}
	return u.show(q, "bucket", page{Title: all[i].Name, Section: "buckets", Data: d})
}

func (u *ui) setGrant(q *request) (int, error) {
	name := q.r.PathValue("name")
	k, err := u.opts.Keys.Get(q.ctx(), q.r.PostFormValue("key"))
	if err != nil {
		return 0, err
	}
	var p meta.Permission
	for field, perm := range map[string]meta.Permission{"read": meta.PermRead, "write": meta.PermWrite, "owner": meta.PermOwner} {
		if q.r.PostFormValue(field) != "" {
			p |= perm
		}
	}
	if err := u.opts.Buckets.Grant(q.ctx(), name, k.ID, p); err != nil {
		return 0, err
	}
	msg := "Access saved for " + k.Name + "."
	if p == 0 {
		msg = k.Name + " no longer has access."
	}
	return u.done(q, bucketPath(name), msg)
}

func (u *ui) deleteBucket(q *request) (int, error) {
	name := q.r.PathValue("name")
	if err := u.opts.Buckets.Remove(q.ctx(), name); err != nil {
		return 0, err
	}
	return u.done(q, "/ui/buckets", "Bucket "+name+" deleted.")
}

type keyRow struct {
	meta.AccessKey
	Buckets int // how many buckets it can use
}

func (u *ui) listKeys(q *request) (int, error) {
	all, ks, err := u.load(q.ctx())
	if err != nil {
		return 0, err
	}
	rows := make([]keyRow, len(ks))
	for i, k := range ks {
		rows[i].AccessKey = k
		for _, b := range all {
			if b.Grants[k.ID] != 0 {
				rows[i].Buckets++
			}
		}
	}
	return u.show(q, "keys", page{Title: "Access keys", Section: "keys", Data: rows})
}

type createdData struct {
	Name          string
	Creds         keys.Credentials
	S3URL, Region string
}

// createKey answers with the secret directly instead of redirecting: it is
// shown once and never kept, not even in the session.
func (u *ui) createKey(q *request) (int, error) {
	name := strings.TrimSpace(q.r.PostFormValue("name"))
	c, err := u.opts.Keys.Create(q.ctx(), name, q.r.PostFormValue("create_bucket") != "")
	if err != nil {
		return 0, err
	}
	return u.show(q, "key-created", page{Title: "Key created", Section: "keys",
		Data: createdData{Name: name, Creds: c, S3URL: u.opts.S3URL, Region: u.opts.Region}})
}

func (u *ui) deleteKey(q *request) (int, error) {
	k, err := u.opts.Keys.Get(q.ctx(), q.r.PathValue("id"))
	if err != nil {
		return 0, err
	}
	if err := u.opts.Keys.Delete(q.ctx(), k.ID); err != nil {
		return 0, err
	}
	return u.done(q, "/ui/keys", "Key "+k.Name+" deleted.")
}
