package s3api

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

// maxCompleteBody bounds a CompleteMultipartUpload request: 10000 parts of
// about 120 bytes of XML each, with room to spare.
const maxCompleteBody = 4 << 20

type initiateMultipartUploadResult struct {
	XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
	Xmlns    string   `xml:"xmlns,attr"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	UploadID string   `xml:"UploadId"`
}

type completeMultipartUpload struct {
	XMLName xml.Name `xml:"CompleteMultipartUpload"`
	Parts   []struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	} `xml:"Part"`
}

type completeMultipartUploadResult struct {
	XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
	Xmlns    string   `xml:"xmlns,attr"`
	Location string   `xml:"Location"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	ETag     string   `xml:"ETag"`
}

type partXML struct {
	PartNumber   int    `xml:"PartNumber"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
}

type listPartsResult struct {
	XMLName              xml.Name  `xml:"ListPartsResult"`
	Xmlns                string    `xml:"xmlns,attr"`
	Bucket               string    `xml:"Bucket"`
	Key                  string    `xml:"Key"`
	UploadID             string    `xml:"UploadId"`
	Initiator            owner     `xml:"Initiator"`
	Owner                owner     `xml:"Owner"`
	StorageClass         string    `xml:"StorageClass"`
	PartNumberMarker     int       `xml:"PartNumberMarker"`
	NextPartNumberMarker int       `xml:"NextPartNumberMarker"`
	MaxParts             int       `xml:"MaxParts"`
	IsTruncated          bool      `xml:"IsTruncated"`
	Parts                []partXML `xml:"Part"`
}

type uploadXML struct {
	Key          string `xml:"Key"`
	UploadID     string `xml:"UploadId"`
	Initiator    owner  `xml:"Initiator"`
	Owner        owner  `xml:"Owner"`
	StorageClass string `xml:"StorageClass"`
	Initiated    string `xml:"Initiated"`
}

type listMultipartUploadsResult struct {
	XMLName            xml.Name    `xml:"ListMultipartUploadsResult"`
	Xmlns              string      `xml:"xmlns,attr"`
	Bucket             string      `xml:"Bucket"`
	KeyMarker          string      `xml:"KeyMarker"`
	UploadIDMarker     string      `xml:"UploadIdMarker"`
	NextKeyMarker      string      `xml:"NextKeyMarker,omitempty"`
	NextUploadIDMarker string      `xml:"NextUploadIdMarker,omitempty"`
	Prefix             string      `xml:"Prefix"`
	MaxUploads         int         `xml:"MaxUploads"`
	IsTruncated        bool        `xml:"IsTruncated"`
	EncodingType       string      `xml:"EncodingType,omitempty"`
	Uploads            []uploadXML `xml:"Upload"`
}

func (a *api) createMultipartUpload(c *call) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermWrite); err != nil {
		return err
	}
	h := c.r.Header
	if err := rejectUnsupportedHeaders(h); err != nil {
		return err
	}
	u, err := a.objects.CreateUpload(c.ctx(), object.CreateUploadInput{
		Bucket: c.route.Bucket, Key: c.route.Key,
		Headers: headersFrom(h), UserMeta: userMetaFrom(h),
	})
	if err != nil {
		return err
	}
	return writeXML(c.w, initiateMultipartUploadResult{
		Xmlns: s3Namespace, Bucket: u.Bucket, Key: u.Key, UploadID: u.ID,
	})
}

// partNumber parses ?partNumber; S3 accepts 1 to 10000.
func partNumber(q url.Values) (int, error) {
	n, err := strconv.Atoi(q.Get("partNumber"))
	if err != nil || n < 1 || n > object.MaxPartNumber {
		return 0, ErrInvalidArgument.WithMessage("Part number must be an integer between 1 and 10000, inclusive.")
	}
	return n, nil
}

func (a *api) uploadPart(c *call) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermWrite); err != nil {
		return err
	}
	q := c.r.URL.Query()
	n, err := partNumber(q)
	if err != nil {
		return err
	}
	body, size, sum, err := uploadBody(c.r)
	if err != nil {
		return err
	}
	p, err := a.objects.UploadPart(c.ctx(), object.UploadPartInput{
		Bucket: c.route.Bucket, Key: c.route.Key, UploadID: q.Get("uploadId"),
		PartNumber: n, Body: body, Size: size, ContentMD5: sum,
	})
	if err != nil {
		return err
	}
	c.w.Header().Set("ETag", p.ETag)
	c.w.WriteHeader(http.StatusOK)
	return nil
}

func (a *api) completeMultipartUpload(c *call) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermWrite); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(c.r.Body, maxCompleteBody+1))
	if err != nil {
		return err
	}
	if len(raw) > maxCompleteBody {
		return ErrMalformedXML.WithMessage("The completion request is too large.")
	}
	var req completeMultipartUpload
	if err := xml.Unmarshal(raw, &req); err != nil {
		return ErrMalformedXML
	}
	parts := make([]object.CompletedPart, len(req.Parts))
	for i, p := range req.Parts {
		parts[i] = object.CompletedPart{Number: p.PartNumber, ETag: p.ETag}
	}
	o, err := a.objects.CompleteUpload(c.ctx(), object.CompleteInput{
		Bucket: c.route.Bucket, Key: c.route.Key, UploadID: c.r.URL.Query().Get("uploadId"), Parts: parts,
	})
	if err != nil {
		return err
	}
	return writeXML(c.w, completeMultipartUploadResult{
		Xmlns: s3Namespace, Location: "/" + c.route.Bucket + "/" + c.route.Key,
		Bucket: c.route.Bucket, Key: c.route.Key, ETag: o.ETag,
	})
}

func (a *api) abortMultipartUpload(c *call) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermWrite); err != nil {
		return err
	}
	if err := a.objects.AbortUpload(c.ctx(), c.route.Bucket, c.route.Key, c.r.URL.Query().Get("uploadId")); err != nil {
		return err
	}
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

// optionalInt parses a non-negative integer query parameter; "" gives 0.
func optionalInt(q url.Values, name string) (int, error) {
	v := q.Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, ErrInvalidArgument.WithMessage(name + " must be a non-negative integer.")
	}
	return n, nil
}

func (a *api) listParts(c *call) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermRead); err != nil {
		return err
	}
	q := c.r.URL.Query()
	maxParts, err := optionalInt(q, "max-parts")
	if err != nil {
		return err
	}
	marker, err := optionalInt(q, "part-number-marker")
	if err != nil {
		return err
	}
	out, err := a.objects.ListParts(c.ctx(), object.ListPartsInput{
		Bucket: c.route.Bucket, Key: c.route.Key, UploadID: q.Get("uploadId"),
		After: marker, MaxParts: maxParts,
	})
	if err != nil {
		return err
	}
	who := owner{ID: c.caller.AccessKeyID, DisplayName: c.caller.AccessKeyID}
	resp := listPartsResult{
		Xmlns: s3Namespace, Bucket: c.route.Bucket, Key: c.route.Key, UploadID: out.Upload.ID,
		Initiator: who, Owner: who, StorageClass: "STANDARD",
		PartNumberMarker: marker, NextPartNumberMarker: out.NextAfter,
		MaxParts: effectiveLimit(maxParts, object.MaxListParts), IsTruncated: out.IsTruncated,
	}
	for _, p := range out.Parts {
		resp.Parts = append(resp.Parts, partXML{
			PartNumber: p.Number, LastModified: xmlTime(p.Modified), ETag: p.ETag, Size: p.Size,
		})
	}
	return writeXML(c.w, resp)
}

func (a *api) listMultipartUploads(c *call) error {
	if _, err := a.buckets.Authorize(c.ctx(), c.caller, c.route.Bucket, meta.PermRead); err != nil {
		return err
	}
	q := c.r.URL.Query()
	if q.Get("delimiter") != "" {
		return ErrNotImplemented.WithMessage("Listing multipart uploads with a delimiter is not supported by jolang.")
	}
	maxUploads, err := optionalInt(q, "max-uploads")
	if err != nil {
		return err
	}
	encode := func(s string) string { return s }
	etype := q.Get("encoding-type")
	switch etype {
	case "":
	case "url":
		encode = url.QueryEscape
	default:
		return ErrInvalidArgument.WithMessage("encoding-type must be url.")
	}
	out, err := a.objects.ListUploads(c.ctx(), object.ListUploadsInput{
		Bucket: c.route.Bucket, Prefix: q.Get("prefix"),
		KeyMarker: q.Get("key-marker"), UploadIDMarker: q.Get("upload-id-marker"), MaxUploads: maxUploads,
	})
	if err != nil {
		return err
	}
	who := owner{ID: c.caller.AccessKeyID, DisplayName: c.caller.AccessKeyID}
	resp := listMultipartUploadsResult{
		Xmlns: s3Namespace, Bucket: c.route.Bucket,
		KeyMarker: encode(q.Get("key-marker")), UploadIDMarker: q.Get("upload-id-marker"),
		NextKeyMarker: encode(out.NextKeyMarker), NextUploadIDMarker: out.NextUploadIDMarker,
		Prefix: encode(q.Get("prefix")), MaxUploads: effectiveLimit(maxUploads, object.MaxListUploads),
		IsTruncated: out.IsTruncated, EncodingType: etype,
	}
	for _, u := range out.Uploads {
		resp.Uploads = append(resp.Uploads, uploadXML{
			Key: encode(u.Key), UploadID: u.ID, Initiator: who, Owner: who,
			StorageClass: "STANDARD", Initiated: xmlTime(u.Initiated),
		})
	}
	return writeXML(c.w, resp)
}

func effectiveLimit(requested, max int) int {
	if requested > 0 && requested < max {
		return requested
	}
	return max
}
