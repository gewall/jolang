package s3api

import (
	"net/http"

	"github.com/gewall/jolang/internal/meta"
)

func (a *api) listBuckets(c *call) error {
	buckets, err := a.buckets.List(c.ctx(), c.caller)
	if err != nil {
		return err
	}
	resp := listAllMyBucketsResult{
		Xmlns: s3Namespace,
		Owner: owner{ID: c.caller.AccessKeyID, DisplayName: c.caller.AccessKeyID},
	}
	for _, b := range buckets {
		resp.Buckets = append(resp.Buckets, bucketXML{Name: b.Name, CreationDate: xmlTime(b.CreatedAt)})
	}
	return writeXML(c.w, resp)
}

func (a *api) createBucket(c *call) error {
	// The optional CreateBucketConfiguration body only names a location;
	// there is one location, so it is not read.
	if err := a.buckets.Create(c.ctx(), c.caller, c.route.Bucket); err != nil {
		return err
	}
	c.w.Header().Set("Location", "/"+c.route.Bucket)
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func (a *api) headBucket(c *call) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermRead); err != nil {
		return err
	}
	c.w.Header().Set("X-Amz-Bucket-Region", a.region)
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func (a *api) deleteBucket(c *call) error {
	if err := a.buckets.Delete(c.ctx(), c.caller, c.route.Bucket); err != nil {
		return err
	}
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (a *api) getBucketLocation(c *call) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermRead); err != nil {
		return err
	}
	return writeXML(c.w, locationConstraint{Xmlns: s3Namespace, Region: a.region})
}
