package s3auth

import (
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"angelcloud/backend/api"
	storagev1 "angelcloud/backend/api/storage/v1"
)

const ControlMax = 8 << 20

var label = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func Host(host, domain string) (namespace, bucket string, virtual, ok bool) {
	if h, _, e := net.SplitHostPort(host); e == nil {
		host = h
	}
	rest, found := strings.CutSuffix(strings.ToLower(host), "."+strings.ToLower(domain))
	if !found {
		return
	}
	p := strings.Split(rest, ".")
	switch len(p) {
	case 1:
		return p[0], "", false, label.MatchString(p[0])
	case 2:
		return p[1], p[0], true, label.MatchString(p[0]) && label.MatchString(p[1])
	}
	return
}
func Request(m *storagev1.SignedRequest) (*http.Request, error) {
	if m == nil || len(m.Method) > 16 || len(m.Authority) > 512 || len(m.EscapedPath) > 16384 || len(m.RawQuery) > 65536 || !strings.HasPrefix(m.EscapedPath, "/") {
		return nil, errors.New("invalid signing metadata")
	}
	u, err := url.ParseRequestURI(m.EscapedPath + func() string {
		if m.RawQuery != "" {
			return "?" + m.RawQuery
		}
		return ""
	}())
	if err != nil {
		return nil, err
	}
	r := &http.Request{Method: m.Method, Host: m.Authority, URL: u, Header: http.Header{}}
	total := 0
	for _, h := range m.Headers {
		total += len(h.Name)
		for _, v := range h.Values {
			total += len(v)
			if strings.ContainsAny(v, "\r\n") {
				return nil, errors.New("invalid header")
			}
			r.Header.Add(h.Name, v)
		}
	}
	if total > 65536 {
		return nil, errors.New("headers too large")
	}
	return r, nil
}

type Plan struct {
	Namespace, Bucket, Key, SourceBucket, SourceKey string
	Operation                                       storagev1.Operation
	File                                            api.FileRequest
	Range                                           bool
	Suffix                                          int64
	Action                                          string
}

func Parse(r *http.Request, domain string, control []byte) (Plan, error) {
	p := Plan{}
	ns, bucket, virtual, ok := Host(r.Host, domain)
	if !ok {
		return p, errors.New("invalid storage hostname")
	}
	p.Namespace = ns
	raw := strings.TrimPrefix(r.URL.Path, "/")
	p.Bucket = bucket
	p.Key = raw
	if !virtual {
		p.Bucket, p.Key, _ = strings.Cut(raw, "/")
	}
	p.File = api.FileRequest{Path: p.Key, UploadID: r.URL.Query().Get("uploadId")}
	q := r.URL.Query()
	method := r.Method
	n, _ := strconv.Atoi(q.Get("partNumber"))
	p.File.PartNumber = n
	switch {
	case q.Has("uploads") && method == "POST" && p.Key != "":
		p.Operation = storagev1.Operation_OP_MULTIPART_CREATE
		p.File.Op = "multipart-create"
	case q.Get("uploadId") != "" && q.Get("partNumber") != "" && method == "PUT":
		p.Operation = storagev1.Operation_OP_PART
		p.File.Op = "part"
	case q.Get("uploadId") != "" && method == "POST":
		p.Operation = storagev1.Operation_OP_MULTIPART_COMPLETE
		p.File.Op = "complete"
		p.File.Replace = true
		p.Action = "s3.upload_completed"
	case q.Get("uploadId") != "" && method == "DELETE":
		p.Operation = storagev1.Operation_OP_MULTIPART_ABORT
		p.File.Op = "abort"
		p.Action = "s3.upload_aborted"
	case q.Has("uploadId") && method == "GET":
		p.Operation = storagev1.Operation_OP_PARTS
		p.File.Op = "list-parts"
		p.File.Cursor = q.Get("part-number-marker")
		if q.Has("part-number-marker") {
			marker, e := strconv.Atoi(p.File.Cursor)
			if e != nil || marker < 0 || marker > 10000 {
				return p, errors.New("invalid part marker")
			}
		}
	case q.Has("uploads") && method == "GET" && p.Key == "":
		p.Operation = storagev1.Operation_OP_UPLOADS
		p.File.Op = "list-uploads"
		p.File.Cursor = q.Get("key-marker")
		p.File.UploadMarker = q.Get("upload-id-marker")
		p.File.Prefix = q.Get("prefix")
		p.File.Delimiter = q.Get("delimiter")
	case method == "POST" && q.Has("delete") && p.Key == "":
		p.Operation = storagev1.Operation_OP_DELETE_MANY
		p.File.Op = "delete-many"
		p.Action = "s3.objects_deleted"
	case method == "GET" && p.Key == "":
		p.Operation = storagev1.Operation_OP_LIST
		p.File.Op = "list"
		p.File.Prefix = q.Get("prefix")
		p.File.Delimiter = q.Get("delimiter")
		p.File.Recursive = p.File.Delimiter == ""
		p.File.Cursor = q.Get("marker")
		if q.Get("list-type") == "2" {
			p.File.Cursor = q.Get("continuation-token")
			if p.File.Cursor == "" {
				p.File.Cursor = q.Get("start-after")
			}
		}
	case method == "GET":
		p.Operation = storagev1.Operation_OP_GET
		p.File.Op = "download"
	case method == "HEAD":
		p.Operation = storagev1.Operation_OP_HEAD
		p.File.Op = "stat"
	case method == "PUT":
		p.Operation = storagev1.Operation_OP_PUT
		p.File.Op = "upload"
		p.File.Replace = true
		p.File.Parents = true
		p.Action = "s3.object_written"
	case method == "DELETE" && p.Key != "":
		p.Operation = storagev1.Operation_OP_DELETE
		p.File.Op = "delete"
		p.Action = "s3.object_deleted"
	default:
		return p, errors.New("unsupported S3 operation")
	}
	if src := r.Header.Get("X-Amz-Copy-Source"); src != "" && (p.Operation == storagev1.Operation_OP_PUT || p.Operation == storagev1.Operation_OP_PART) {
		src, _, _ = strings.Cut(strings.TrimPrefix(src, "/"), "?")
		src, err := url.PathUnescape(src)
		if err != nil {
			return p, err
		}
		p.SourceBucket, p.SourceKey, _ = strings.Cut(src, "/")
		if p.SourceBucket == "" || p.SourceKey == "" {
			return p, errors.New("invalid copy source")
		}
		if p.Operation == storagev1.Operation_OP_PUT {
			p.Operation = storagev1.Operation_OP_COPY
			p.File.Op = "copy"
			p.Action = "s3.object_copied"
		} else {
			p.Operation = storagev1.Operation_OP_PART_COPY
			p.File.Op = "part-copy"
		}
		p.File.Path = p.SourceKey
		p.File.Destination = p.Key
		p.File.Parents = true
	}
	var limit string
	switch p.File.Op {
	case "list":
		limit = "max-keys"
	case "list-parts":
		limit = "max-parts"
	case "list-uploads":
		limit = "max-uploads"
	}
	if limit != "" {
		p.File.MaxKeys = 1000
		if q.Has(limit) {
			n, e := strconv.Atoi(q.Get(limit))
			if e != nil || n < 0 {
				return p, errors.New("invalid page size")
			}
			p.File.MaxKeys = min(n, 1000)
			p.File.EmptyPage = n == 0
		}
	}
	rangeHeader := r.Header.Get("Range")
	if p.SourceBucket != "" {
		rangeHeader = r.Header.Get("X-Amz-Copy-Source-Range")
	}
	if rangeHeader != "" && !strings.Contains(rangeHeader, ",") {
		first, last, found := strings.Cut(strings.TrimPrefix(rangeHeader, "bytes="), "-")
		if !strings.HasPrefix(rangeHeader, "bytes=") || !found {
			return p, errors.New("invalid range")
		}
		if first == "" {
			p.Suffix, _ = strconv.ParseInt(last, 10, 64)
			if p.Suffix <= 0 {
				return p, errors.New("invalid range")
			}
			p.Range = true
		} else {
			offset, e := strconv.ParseInt(first, 10, 64)
			if e != nil || offset < 0 {
				return p, errors.New("invalid range")
			}
			p.File.Offset = offset
			p.Range = true
			if last != "" {
				end, e := strconv.ParseInt(last, 10, 64)
				if e != nil || end < offset || end == int64(^uint64(0)>>1) {
					return p, errors.New("invalid range")
				}
				p.File.Length = end - offset + 1
			}
		}
	}
	if p.SourceBucket != "" && rangeHeader != "" && (!p.Range || p.Suffix != 0 || p.File.Length == 0) {
		return p, errors.New("invalid copy range")
	}
	if len(control) > ControlMax {
		return p, errors.New("XML too large")
	}
	if p.Operation == storagev1.Operation_OP_MULTIPART_COMPLETE || p.Operation == storagev1.Operation_OP_DELETE_MANY {
		b, err := io.ReadAll(CheckBody(strings.NewReader(string(control)), r.Header))
		if err != nil {
			return p, err
		}
		if p.Operation == storagev1.Operation_OP_MULTIPART_COMPLETE {
			var v struct {
				Parts []struct {
					Number int    `xml:"PartNumber"`
					ETag   string `xml:"ETag"`
				} `xml:"Part"`
			}
			if xml.Unmarshal(b, &v) != nil || len(v.Parts) == 0 || len(v.Parts) > 10000 {
				return p, errors.New("invalid multipart XML")
			}
			for _, part := range v.Parts {
				p.File.Parts = append(p.File.Parts, api.FilePart{Number: part.Number, ETag: strings.Trim(part.ETag, `"`)})
			}
		} else {
			var v struct {
				Objects []struct {
					Key string `xml:"Key"`
				} `xml:"Object"`
			}
			if xml.Unmarshal(b, &v) != nil || len(v.Objects) > 1000 {
				return p, errors.New("invalid delete XML")
			}
			for _, o := range v.Objects {
				p.File.Paths = append(p.File.Paths, o.Key)
			}
		}
	}
	return p, nil
}

// Anonymous allows unsigned GET and HEAD of an object in a public bucket.
// Ordinary query parameters are ignored, as on S3; the operation chosen by
// Parse is what decides whether an anonymous request is a read. A presigned
// request never reaches this check because AccessKey reports it as supplied.
func Anonymous(_ *http.Request, p Plan, public bool) bool {
	return public && p.Key != "" && (p.Operation == storagev1.Operation_OP_GET || p.Operation == storagev1.Operation_OP_HEAD)
}
func ReadOnly(op storagev1.Operation) bool {
	switch op {
	case storagev1.Operation_OP_LIST, storagev1.Operation_OP_HEAD, storagev1.Operation_OP_GET, storagev1.Operation_OP_PARTS, storagev1.Operation_OP_UPLOADS, storagev1.Operation_OP_COPY_SOURCE:
		return true
	}
	return false
}

// AllowedWhileRestricted preserves the volume gateway's overdrawn-namespace rules.
func AllowedWhileRestricted(op string) bool {
	switch op {
	case "list", "stat", "list-parts", "list-uploads", "delete", "delete-many", "abort":
		return true
	}
	return false
}
