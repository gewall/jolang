package s3api

import (
	"encoding/base64"
	"net/url"

	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

// listParams are the query parameters shared by ListObjects v1 and v2.
type listParams struct {
	in     object.ListInput
	encode func(string) string // identity, or URL encoding for encoding-type=url
	etype  string
}

func (a *api) parseList(c *call, after string) (listParams, error) {
	q := c.r.URL.Query()
	maxKeys, err := parseMaxKeys(q.Get("max-keys"))
	if err != nil {
		return listParams{}, err
	}
	p := listParams{
		in: object.ListInput{
			Bucket: c.route.Bucket, Prefix: q.Get("prefix"), Delimiter: q.Get("delimiter"),
			After: after, MaxKeys: maxKeys,
		},
		encode: func(s string) string { return s },
		etype:  q.Get("encoding-type"),
	}
	switch p.etype {
	case "":
	case "url":
		p.encode = url.QueryEscape
	default:
		return listParams{}, ErrInvalidArgument.WithMessage("encoding-type must be url.")
	}
	return p, nil
}

func (a *api) list(c *call, p listParams) (object.ListOutput, []contentXML, []commonPrefixXML, error) {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermRead); err != nil {
		return object.ListOutput{}, nil, nil, err
	}
	out, err := a.objects.List(c.ctx(), p.in)
	if err != nil {
		return object.ListOutput{}, nil, nil, err
	}
	contents := make([]contentXML, len(out.Objects))
	for i, o := range out.Objects {
		contents[i] = contentXML{
			Key: p.encode(o.Key), LastModified: xmlTime(o.Modified),
			ETag: o.ETag, Size: o.Size, StorageClass: "STANDARD",
		}
	}
	prefixes := make([]commonPrefixXML, len(out.CommonPrefixes))
	for i, cp := range out.CommonPrefixes {
		prefixes[i] = commonPrefixXML{Prefix: p.encode(cp)}
	}
	return out, contents, prefixes, nil
}

func (a *api) listObjectsV2(c *call) error {
	q := c.r.URL.Query()
	token := q.Get("continuation-token")
	after := q.Get("start-after")
	if token != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil {
			return ErrInvalidArgument.WithMessage("The continuation token provided is incorrect.")
		}
		after = string(decoded)
	}
	p, err := a.parseList(c, after)
	if err != nil {
		return err
	}
	out, contents, prefixes, err := a.list(c, p)
	if err != nil {
		return err
	}
	resp := listBucketResultV2{
		Xmlns: s3Namespace, Name: c.route.Bucket,
		Prefix: p.encode(p.in.Prefix), Delimiter: p.encode(p.in.Delimiter),
		MaxKeys: p.in.MaxKeys, KeyCount: len(contents) + len(prefixes),
		IsTruncated: out.IsTruncated, ContinuationToken: token,
		StartAfter: p.encode(q.Get("start-after")), EncodingType: p.etype,
		Contents: contents, CommonPrefixes: prefixes,
	}
	if out.IsTruncated {
		// Opaque to the client, but it only ever holds a key it was shown.
		resp.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(out.NextAfter))
	}
	return writeXML(c.w, resp)
}

func (a *api) listObjectsV1(c *call) error {
	marker := c.r.URL.Query().Get("marker")
	p, err := a.parseList(c, marker)
	if err != nil {
		return err
	}
	out, contents, prefixes, err := a.list(c, p)
	if err != nil {
		return err
	}
	resp := listBucketResultV1{
		Xmlns: s3Namespace, Name: c.route.Bucket,
		Prefix: p.encode(p.in.Prefix), Marker: p.encode(marker),
		MaxKeys: p.in.MaxKeys, Delimiter: p.encode(p.in.Delimiter),
		IsTruncated: out.IsTruncated, EncodingType: p.etype,
		Contents: contents, CommonPrefixes: prefixes,
	}
	if out.IsTruncated {
		resp.NextMarker = p.encode(out.NextAfter)
	}
	return writeXML(c.w, resp)
}
