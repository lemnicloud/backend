package platform

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"angelcloud/backend/internal/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
)

const storageDomainKey = "storage.domain"

// The most an S3 XML request body can hold: 10,000 multipart parts, or 1,000 keys to delete.
const s3XMLBodyMax = 8 << 20

func (p *Platform) loadStorageDomain(app core.App) {
	domain := strings.ToLower(configString(app, storageDomainKey))
	p.storageDomain.Store(&domain)
}

func (p *Platform) storageDomainName() string {
	if domain := p.storageDomain.Load(); domain != nil {
		return *domain
	}
	return ""
}

func (p *Platform) storageHost(host string) bool {
	domain := p.storageDomainName()
	if domain == "" {
		return false
	}
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func splitStorageHost(host, domain string) (slug, volume string, virtual bool, ok bool) {
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	rest, found := strings.CutSuffix(host, "."+strings.ToLower(domain))
	if !found || rest == "" || strings.Contains(rest, "..") {
		return "", "", false, false
	}
	parts := strings.Split(rest, ".")
	switch len(parts) {
	case 1:
		return parts[0], "", false, migrations.DNSLabelRe.MatchString(parts[0])
	case 2:
		return parts[1], parts[0], true, migrations.DNSLabelRe.MatchString(parts[1]) && migrations.DNSLabelRe.MatchString(parts[0])
	default:
		return "", "", false, false
	}
}

func (p *Platform) serveS3(e *core.RequestEvent) error {
	domain := p.storageDomainName()
	slug, virtualVolume, virtual, ok := splitStorageHost(e.Request.Host, domain)
	if !ok {
		return s3Error(e, 404, "NoSuchBucket", "The specified bucket does not exist.")
	}
	ns, err := p.app.FindFirstRecordByData("namespaces", "slug", slug)
	if err != nil {
		return s3Error(e, 404, "NoSuchBucket", "The specified bucket does not exist.")
	}
	sig, signed := parseSigV4(e.Request)
	var actor string
	if signed {
		key, found := p.storageSecret(sig.accessKey)
		if !found || key.namespace != ns.Id || !sig.valid(e.Request, key.secret, time.Now().UTC()) {
			return s3Error(e, 403, "SignatureDoesNotMatch", "The request signature does not match.")
		}
		if strings.HasPrefix(sig.payloadHash, "STREAMING-AWS4-HMAC-SHA256-PAYLOAD") {
			return s3Error(e, 400, "InvalidRequest", "Signed streaming payload is not supported.")
		}
		actor = sig.accessKey
	}
	bucket, keyPath := s3Path(e.Request.URL.Path, virtual, virtualVolume)
	if bucket == "" && !virtual {
		if !signed {
			return s3Error(e, 403, "AccessDenied", "Access Denied.")
		}
		if e.Request.Method == http.MethodGet {
			return p.s3ListBuckets(e, ns.Id)
		}
		return s3Error(e, 405, "MethodNotAllowed", "The specified method is not allowed.")
	}
	volume := p.s3Volume(ns.Id, bucket)
	if volume == nil {
		return s3Error(e, 404, "NoSuchBucket", "The specified bucket does not exist.")
	}
	if !signed && !s3AnonymousRead(e.Request, volume, keyPath) {
		return s3Error(e, 403, "AccessDenied", "Access Denied.")
	}
	// An overdrawn namespace is held to listing and deleting where the operation is staged.
	if event := p.s3Activity(e, volume, keyPath, actor); event != nil {
		return p.externalActivity(e, *event, func() error { return p.s3Object(e, volume, keyPath, actor) })
	}
	return p.s3Object(e, volume, keyPath, actor)
}

func s3AnonymousRead(r *http.Request, volume *core.Record, key string) bool {
	if !volume.GetBool("public") || key == "" {
		return false
	}
	if r.URL.RawQuery != "" && !onlyPresignQuery(r.URL.Query()) {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return r.URL.Query().Get("uploadId") == ""
	default:
		return false
	}
}

func onlyPresignQuery(v url.Values) bool {
	for key := range v {
		if !strings.HasPrefix(key, "X-Amz-") {
			return false
		}
	}
	return true
}

func s3Path(raw string, virtual bool, virtualVolume string) (bucket, key string) {
	raw = strings.TrimPrefix(raw, "/")
	if virtual {
		return virtualVolume, raw
	}
	bucket, key, _ = strings.Cut(raw, "/")
	return bucket, key
}

func (p *Platform) s3Volume(namespace, name string) *core.Record {
	if name == "" || strings.Contains(name, "/") {
		return nil
	}
	row, err := p.app.FindFirstRecordByFilter("volumes", "namespace = {:n} && name = {:name}", map[string]any{"n": namespace, "name": name})
	if err != nil || !row.GetBool("s3") || row.GetString("status") != "ready" || row.GetString("desired_state") == "deleted" {
		return nil
	}
	return row
}

func (p *Platform) s3ListBuckets(e *core.RequestEvent, namespace string) error {
	rows, err := p.app.FindRecordsByFilter("volumes", "namespace = {:n} && s3 = true && status = 'ready' && desired_state != 'deleted'", "name", 0, 0, map[string]any{"n": namespace})
	if err != nil {
		return s3Error(e, 500, "InternalError", "Could not list buckets.")
	}
	type bucket struct {
		XMLName      xml.Name `xml:"Bucket"`
		Name         string   `xml:"Name"`
		CreationDate string   `xml:"CreationDate"`
	}
	out := struct {
		XMLName xml.Name `xml:"ListAllMyBucketsResult"`
		Buckets []bucket `xml:"Buckets>Bucket"`
	}{}
	for _, row := range rows {
		out.Buckets = append(out.Buckets, bucket{Name: row.GetString("name"), CreationDate: row.GetDateTime("created").Time().UTC().Format(time.RFC3339)})
	}
	return writeXML(e, out)
}

func (p *Platform) s3Object(e *core.RequestEvent, volume *core.Record, key, actor string) error {
	q := e.Request.URL.Query()
	switch {
	case q.Has("uploads") && e.Request.Method == http.MethodPost && key != "":
		return p.s3Call(e, volume, actor, api.FileRequest{Op: "multipart-create", Path: key}, func(resp api.FileResponse) error {
			return writeXML(e, struct {
				XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
				Bucket   string   `xml:"Bucket"`
				Key      string   `xml:"Key"`
				UploadId string   `xml:"UploadId"`
			}{Bucket: volume.GetString("name"), Key: key, UploadId: resp.UploadID})
		})
	case q.Get("uploadId") != "" && q.Get("partNumber") != "" && e.Request.Method == http.MethodPut:
		n, _ := strconv.Atoi(q.Get("partNumber"))
		req := api.FileRequest{Op: "part", UploadID: q.Get("uploadId"), PartNumber: n, Path: key}
		if src := e.Request.Header.Get("X-Amz-Copy-Source"); src != "" {
			return p.s3CopyPart(e, volume, actor, req, src)
		}
		return p.s3Upload(e, volume, actor, req)
	case q.Get("uploadId") != "" && e.Request.Method == http.MethodPost:
		return p.s3Complete(e, volume, actor, key, q.Get("uploadId"))
	case q.Get("uploadId") != "" && e.Request.Method == http.MethodDelete:
		return p.s3Call(e, volume, actor, api.FileRequest{Op: "abort", UploadID: q.Get("uploadId"), Path: key}, func(api.FileResponse) error {
			e.Response.WriteHeader(204)
			return nil
		})
	case q.Has("uploadId") && e.Request.Method == http.MethodGet:
		return p.s3Call(e, volume, actor, api.FileRequest{Op: "list-parts", UploadID: q.Get("uploadId")}, func(resp api.FileResponse) error {
			type part struct {
				Number int    `xml:"PartNumber"`
				ETag   string `xml:"ETag"`
			}
			out := struct {
				XMLName xml.Name `xml:"ListPartsResult"`
				Parts   []part   `xml:"Part"`
			}{}
			for _, item := range resp.Parts {
				out.Parts = append(out.Parts, part{Number: item.Number, ETag: `"` + item.ETag + `"`})
			}
			return writeXML(e, out)
		})
	case q.Has("uploads") && e.Request.Method == http.MethodGet && key == "":
		return p.s3Call(e, volume, actor, api.FileRequest{Op: "list-uploads"}, func(resp api.FileResponse) error {
			type up struct {
				Key      string `xml:"Key"`
				UploadId string `xml:"UploadId"`
			}
			out := struct {
				XMLName xml.Name `xml:"ListMultipartUploadsResult"`
				Uploads []up     `xml:"Upload"`
			}{}
			for _, item := range resp.Entries {
				out.Uploads = append(out.Uploads, up{Key: item.Name, UploadId: item.Type})
			}
			return writeXML(e, out)
		})
	case e.Request.Method == http.MethodPost && q.Has("delete") && key == "":
		return p.s3DeleteMany(e, volume, actor)
	}
	switch e.Request.Method {
	case http.MethodGet, http.MethodHead:
		if key == "" {
			if e.Request.Method == http.MethodHead {
				e.Response.WriteHeader(200)
				return nil
			}
			return p.s3List(e, volume)
		}
		if e.Request.Method == http.MethodHead {
			return p.s3Head(e, volume, actor, key)
		}
		return p.s3Get(e, volume, actor, key)
	case http.MethodPut:
		if src := e.Request.Header.Get("X-Amz-Copy-Source"); src != "" && key != "" {
			return p.s3Copy(e, volume, actor, key, src)
		}
		if key == "" {
			if e.Request.URL.RawQuery != "" {
				return s3Error(e, 501, "NotImplemented", "Bucket configuration is not supported.")
			}
			return s3Error(e, 409, "BucketAlreadyOwnedByYou", "Buckets are created in the console.")
		}
		return p.s3Upload(e, volume, actor, api.FileRequest{Op: "upload", Path: key, Replace: true, Parents: true})
	case http.MethodDelete:
		if key == "" {
			return s3Error(e, 405, "MethodNotAllowed", "Bucket deletion is not supported.")
		}
		return p.s3Call(e, volume, actor, api.FileRequest{Op: "delete", Path: key}, func(api.FileResponse) error {
			e.Response.WriteHeader(204)
			return nil
		})
	default:
		return s3Error(e, 405, "MethodNotAllowed", "The specified method is not allowed.")
	}
}

// s3List answers ListObjects (V1, paged by marker) and ListObjectsV2 (list-type=2, paged by
// continuation-token or start-after). The runner's cursor is the last key returned, so both
// styles map onto it.
func (p *Platform) s3List(e *core.RequestEvent, volume *core.Record) error {
	q := e.Request.URL.Query()
	v2 := q.Get("list-type") == "2"
	maxKeys, err := strconv.Atoi(q.Get("max-keys"))
	if err != nil || maxKeys <= 0 || maxKeys > 1000 {
		maxKeys = 1000
	}
	cursor := q.Get("marker")
	if v2 {
		cursor = q.Get("continuation-token")
		if cursor == "" {
			cursor = q.Get("start-after")
		}
	}
	resp, err := p.callVolume(e.Request.Context(), volume, "", api.FileRequest{
		Op: "list", Prefix: q.Get("prefix"), Delimiter: q.Get("delimiter"), MaxKeys: maxKeys, Cursor: cursor, Recursive: q.Get("delimiter") == "",
	}, nil)
	if err != nil {
		return s3Status(e, err)
	}
	if resp.Status >= 400 {
		return s3FromFile(e, resp)
	}
	type content struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	}
	type prefix struct {
		Prefix string `xml:"Prefix"`
	}
	out := struct {
		XMLName               xml.Name  `xml:"ListBucketResult"`
		Name                  string    `xml:"Name"`
		Prefix                string    `xml:"Prefix"`
		Delimiter             string    `xml:"Delimiter,omitempty"`
		MaxKeys               int       `xml:"MaxKeys"`
		Marker                *string   `xml:"Marker"`
		NextMarker            string    `xml:"NextMarker,omitempty"`
		ContinuationToken     string    `xml:"ContinuationToken,omitempty"`
		StartAfter            string    `xml:"StartAfter,omitempty"`
		NextContinuationToken string    `xml:"NextContinuationToken,omitempty"`
		KeyCount              *int      `xml:"KeyCount"`
		IsTruncated           bool      `xml:"IsTruncated"`
		Contents              []content `xml:"Contents"`
		CommonPrefixes        []prefix  `xml:"CommonPrefixes"`
	}{Name: volume.GetString("name"), Prefix: q.Get("prefix"), Delimiter: q.Get("delimiter"), MaxKeys: maxKeys, IsTruncated: resp.Next != ""}
	if v2 {
		out.ContinuationToken = q.Get("continuation-token")
		out.StartAfter = q.Get("start-after")
		out.NextContinuationToken = resp.Next
	} else {
		marker := q.Get("marker")
		out.Marker = &marker
		out.NextMarker = resp.Next
	}
	for _, item := range resp.Entries {
		if item.Type == "prefix" {
			out.CommonPrefixes = append(out.CommonPrefixes, prefix{Prefix: item.Name})
			continue
		}
		out.Contents = append(out.Contents, content{Key: item.Name, Size: item.Size, LastModified: item.Modified.UTC().Format(time.RFC3339)})
	}
	if v2 {
		count := len(out.Contents) + len(out.CommonPrefixes)
		out.KeyCount = &count
	}
	return writeXML(e, out)
}

func (p *Platform) s3Head(e *core.RequestEvent, volume *core.Record, actor, key string) error {
	resp, err := p.callVolume(e.Request.Context(), volume, actor, api.FileRequest{Op: "stat", Path: key}, nil)
	if err != nil {
		return s3Status(e, err)
	}
	if resp.Status >= 400 || resp.Content != "file" {
		if resp.Status < 400 {
			resp.Status = 404
		}
		return s3FromFile(e, resp)
	}
	e.Response.Header().Set("ETag", `"`+resp.ETag+`"`)
	e.Response.Header().Set("Content-Length", strconv.FormatInt(resp.Size, 10))
	e.Response.Header().Set("Last-Modified", resp.Modified.UTC().Format(http.TimeFormat))
	e.Response.Header().Set("Accept-Ranges", "bytes")
	e.Response.WriteHeader(200)
	return nil
}

func (p *Platform) s3Get(e *core.RequestEvent, volume *core.Record, actor, key string) error {
	req := api.FileRequest{Op: "download", Path: key}
	rng, ranged := parseRange(e.Request.Header.Get("Range"))
	if ranged && rng.suffix {
		// The last N bytes: the runner takes an offset, so find the size first.
		resp, err := p.callVolume(e.Request.Context(), volume, actor, api.FileRequest{Op: "stat", Path: key}, nil)
		if err != nil {
			return s3Status(e, err)
		}
		if resp.Status >= 400 || resp.Content != "file" {
			if resp.Status < 400 {
				resp.Status = 404
			}
			return s3FromFile(e, resp)
		}
		if rng.length == 0 || resp.Size == 0 {
			return s3InvalidRange(e, resp.Size)
		}
		rng.start = max(resp.Size-rng.length, 0)
		rng.length = resp.Size - rng.start
	}
	if ranged {
		req.Offset, req.Length = rng.start, rng.length
	}
	return p.s3Download(e, volume, actor, req, ranged)
}

func (p *Platform) s3Upload(e *core.RequestEvent, volume *core.Record, actor string, req api.FileRequest) error {
	// Objects can take longer than the server's absolute deadlines, and aren't kept here. The
	// router's replayable reader would copy each one to memory, and the read deadline slides.
	control := http.NewResponseController(e.Response)
	_ = control.SetWriteDeadline(time.Time{})
	_ = control.EnableFullDuplex()
	raw := io.Reader(e.Request.Body)
	if replay, ok := e.Request.Body.(*router.RereadableReadCloser); ok {
		raw = replay.ReadCloser
	}
	body := decodeS3Body(&fileHTTPReader{ctx: e.Request.Context(), body: raw, control: control}, e.Request.Header)
	resp, err := p.callVolume(e.Request.Context(), volume, actor, req, body)
	if err != nil {
		return s3Status(e, err)
	}
	if resp.Status >= 400 {
		return s3FromFile(e, resp)
	}
	if resp.ETag != "" {
		e.Response.Header().Set("ETag", `"`+resp.ETag+`"`)
	}
	e.Response.WriteHeader(200)
	return nil
}

// parseCopySource reads X-Amz-Copy-Source: a URL-encoded /bucket/key, maybe with a versionId.
func parseCopySource(src string) (bucket, key string) {
	src, _, _ = strings.Cut(strings.TrimPrefix(src, "/"), "?")
	if decoded, err := url.PathUnescape(src); err == nil {
		src = decoded
	}
	bucket, key, _ = strings.Cut(src, "/")
	return bucket, key
}

func (p *Platform) s3Copy(e *core.RequestEvent, volume *core.Record, actor, key, src string) error {
	srcBucket, srcKey := parseCopySource(src)
	source := p.s3Volume(volume.GetString("namespace"), srcBucket)
	if source == nil {
		return s3Error(e, 404, "NoSuchBucket", "The specified bucket does not exist.")
	}
	req := api.FileRequest{Op: "copy", Path: srcKey, Destination: key, Replace: true, Parents: true}
	if source.Id != volume.Id {
		req.DestinationVolume = source.Id
		req.Path = srcKey
		req.Destination = key
	}
	resp, err := p.callVolume(e.Request.Context(), volume, actor, req, nil)
	if err != nil {
		return s3Status(e, err)
	}
	if resp.Status >= 400 {
		return s3FromFile(e, resp)
	}
	return writeXML(e, struct {
		XMLName xml.Name `xml:"CopyObjectResult"`
		ETag    string   `xml:"ETag"`
	}{ETag: `"` + resp.ETag + `"`})
}

func (p *Platform) s3CopyPart(e *core.RequestEvent, volume *core.Record, actor string, req api.FileRequest, src string) error {
	srcBucket, srcKey := parseCopySource(src)
	source := p.s3Volume(volume.GetString("namespace"), srcBucket)
	if source == nil {
		return s3Error(e, 404, "NoSuchBucket", "The specified bucket does not exist.")
	}
	var start, length int64
	if h := e.Request.Header.Get("X-Amz-Copy-Source-Range"); h != "" {
		// S3 takes only an explicit first-last range here.
		rng, ok := parseRange(h)
		if !ok || rng.suffix || rng.length == 0 {
			return s3Error(e, 400, "InvalidArgument", "The x-amz-copy-source-range value must be of the form bytes=first-last.")
		}
		start, length = rng.start, rng.length
	}
	part := api.FileRequest{Op: "part-copy", Path: srcKey, Destination: req.Path, UploadID: req.UploadID, PartNumber: req.PartNumber, DestinationVolume: source.Id, Offset: start, Length: length}
	if source.Id == volume.Id {
		part.DestinationVolume = ""
	}
	return p.s3Call(e, volume, actor, part, func(resp api.FileResponse) error {
		e.Response.Header().Set("ETag", `"`+resp.ETag+`"`)
		e.Response.WriteHeader(200)
		return nil
	})
}

func (p *Platform) s3Complete(e *core.RequestEvent, volume *core.Record, actor, key, uploadID string) error {
	var body struct {
		Parts []struct {
			Number int    `xml:"PartNumber"`
			ETag   string `xml:"ETag"`
		} `xml:"Part"`
	}
	if failed := readS3XML(e, &body); failed != nil {
		return failed()
	}
	parts := make([]api.FilePart, 0, len(body.Parts))
	for _, part := range body.Parts {
		parts = append(parts, api.FilePart{Number: part.Number, ETag: strings.Trim(part.ETag, `"`)})
	}
	// S3 replaces an existing object.
	return p.s3Call(e, volume, actor, api.FileRequest{Op: "complete", Path: key, UploadID: uploadID, Parts: parts, Replace: true}, func(resp api.FileResponse) error {
		return writeXML(e, struct {
			XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
			Bucket  string   `xml:"Bucket"`
			Key     string   `xml:"Key"`
			ETag    string   `xml:"ETag"`
		}{Bucket: volume.GetString("name"), Key: key, ETag: `"` + resp.ETag + `"`})
	})
}

func (p *Platform) s3DeleteMany(e *core.RequestEvent, volume *core.Record, actor string) error {
	var body struct {
		Quiet   bool `xml:"Quiet"`
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	if failed := readS3XML(e, &body); failed != nil {
		return failed()
	}
	if details, ok := e.Get("activity_external_details").(map[string]any); ok {
		details["count"] = len(body.Objects)
		keys := []string{}
		for _, object := range body.Objects[:min(10, len(body.Objects))] {
			keys = append(keys, activityText(object.Key))
		}
		details["keys"] = keys
	}
	paths := make([]string, 0, len(body.Objects))
	for _, object := range body.Objects {
		paths = append(paths, object.Key)
	}
	return p.s3Call(e, volume, actor, api.FileRequest{Op: "delete-many", Paths: paths}, func(resp api.FileResponse) error {
		type errItem struct {
			Key     string `xml:"Key"`
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		}
		type deleted struct {
			Key string `xml:"Key"`
		}
		out := struct {
			XMLName xml.Name  `xml:"DeleteResult"`
			Deleted []deleted `xml:"Deleted"`
			Errors  []errItem `xml:"Error"`
		}{}
		if details, ok := e.Get("activity_external_details").(map[string]any); ok {
			details["failed_count"] = len(resp.Entries)
			details["succeeded_count"] = len(paths) - len(resp.Entries)
		}
		failed := make(map[string]bool, len(resp.Entries))
		for _, item := range resp.Entries {
			failed[item.Name] = true
			out.Errors = append(out.Errors, errItem{Key: item.Name, Code: "InternalError", Message: item.Type})
		}
		if !body.Quiet {
			for _, key := range paths {
				if !failed[key] {
					out.Deleted = append(out.Deleted, deleted{Key: key})
				}
			}
		}
		return writeXML(e, out)
	})
}

// readS3XML reads a small XML request, checking the signed body hash. On failure the returned
// function writes the error response.
func readS3XML(e *core.RequestEvent, v any) func() error {
	raw, err := io.ReadAll(checkContentHash(io.LimitReader(e.Request.Body, s3XMLBodyMax), e.Request.Header))
	if errors.Is(err, errContentHash) {
		return func() error { return s3ContentHashError(e) }
	}
	if err != nil || xml.Unmarshal(raw, v) != nil {
		return func() error {
			return s3Error(e, 400, "MalformedXML", "The XML you provided was not well-formed.")
		}
	}
	return nil
}

func (p *Platform) s3Call(e *core.RequestEvent, volume *core.Record, actor string, req api.FileRequest, ok func(api.FileResponse) error) error {
	resp, err := p.callVolume(e.Request.Context(), volume, actor, req, nil)
	if err != nil {
		return s3Status(e, err)
	}
	if resp.Status >= 400 {
		return s3FromFile(e, resp)
	}
	return ok(resp)
}

func (p *Platform) callVolume(ctx context.Context, volume *core.Record, actor string, req api.FileRequest, body io.Reader) (api.FileResponse, error) {
	op, err := p.stageVolumeOp(volume, actor, req)
	if err != nil {
		return api.FileResponse{}, err
	}
	op.skipUser = true
	h := p.files
	defer func() {
		h.mu.Lock()
		delete(h.ops, op.offer.ID)
		close(op.done)
		h.mu.Unlock()
		h.active.Done()
	}()
	if !p.dispatchFileGRPC(op) {
		return api.FileResponse{Status: 503, Error: "Runner didn't accept the operation."}, nil
	}
	if req.Op == "upload" || req.Op == "part" {
		resp, ready, err := p.waitReady(ctx, op)
		if err != nil {
			p.cancelFile(op)
			return api.FileResponse{}, err
		}
		if !ready {
			return resp, nil
		}
		if err := copyUpload(ctx, op, body, func(n int) { p.s3Transfers.addReceive(volume, n) }); err != nil {
			p.cancelFile(op)
			return api.FileResponse{}, err
		}
	}
	return p.waitFileResult(ctx, op)
}

func (p *Platform) s3Download(e *core.RequestEvent, volume *core.Record, actor string, req api.FileRequest, ranged bool) error {
	ctx := e.Request.Context()
	op, err := p.stageVolumeOp(volume, actor, req)
	if err != nil {
		return s3Status(e, err)
	}
	op.skipUser = true
	h := p.files
	defer func() {
		h.mu.Lock()
		delete(h.ops, op.offer.ID)
		close(op.done)
		h.mu.Unlock()
		h.active.Done()
	}()
	if !p.dispatchFileGRPC(op) {
		return s3Error(e, 503, "ServiceUnavailable", "The volume's runner is unavailable.")
	}
	control := http.NewResponseController(e.Response)
	header := false
	var terminal *api.FileResponse
	for {
		var msg *runnerv1.TransferRunner
		if terminal != nil {
			select {
			case msg = <-op.fromRun:
			default:
				if !header {
					return s3FromFile(e, *terminal)
				}
				return nil
			}
		} else {
			select {
			case msg = <-op.fromRun:
			case resp := <-op.result:
				terminal = &resp
				continue
			case <-ctx.Done():
				p.cancelFile(op)
				return ctx.Err()
			}
		}
		if res := msg.GetResult(); res != nil && !res.GetOk() {
			if header {
				return nil
			}
			return s3FromFile(e, transferResponse(res))
		}
		if hdr := msg.GetHeader(); hdr != nil {
			if ranged && hdr.Total != nil && req.Offset >= hdr.GetTotal() {
				p.cancelFile(op)
				return s3InvalidRange(e, hdr.GetTotal())
			}
			header = true
			e.Response.Header().Set("Accept-Ranges", "bytes")
			e.Response.Header().Set("Content-Length", strconv.FormatInt(hdr.GetSize(), 10))
			e.Response.Header().Set("Content-Type", "application/octet-stream")
			if hdr.GetEtag() != "" {
				e.Response.Header().Set("ETag", `"`+hdr.GetEtag()+`"`)
			}
			if ranged {
				if hdr.Total != nil {
					e.Response.Header().Set("Content-Range", "bytes "+strconv.FormatInt(req.Offset, 10)+"-"+strconv.FormatInt(req.Offset+hdr.GetSize()-1, 10)+"/"+strconv.FormatInt(hdr.GetTotal(), 10))
				}
				e.Response.WriteHeader(206)
			} else {
				e.Response.WriteHeader(200)
			}
			continue
		}
		if chunk := msg.GetChunk(); chunk != nil {
			_ = control.SetWriteDeadline(time.Now().Add(api.FileIdle))
			n, err := e.Response.Write(chunk.GetData())
			p.s3Transfers.addTransmit(volume, n)
			if err != nil {
				return err
			}
			continue
		}
		if msg.GetEnd() != nil {
			return nil
		}
	}
}

// byteRange is one Range header. With suffix set, length is the count of trailing bytes and
// start is not known yet. Otherwise length 0 means through the end of the file.
type byteRange struct {
	start, length int64
	suffix        bool
}

// parseRange reads a single "bytes=" range. Anything else, including several ranges, is
// ignored and the whole object is sent, as S3 does.
func parseRange(h string) (byteRange, bool) {
	h, found := strings.CutPrefix(strings.TrimSpace(h), "bytes=")
	if !found {
		return byteRange{}, false
	}
	left, right, found := strings.Cut(h, "-")
	if !found {
		return byteRange{}, false
	}
	if left == "" {
		n, err := strconv.ParseInt(right, 10, 64)
		if err != nil || n < 0 {
			return byteRange{}, false
		}
		return byteRange{length: n, suffix: true}, true
	}
	start, err := strconv.ParseInt(left, 10, 64)
	if err != nil || start < 0 {
		return byteRange{}, false
	}
	if right == "" {
		return byteRange{start: start}, true
	}
	end, err := strconv.ParseInt(right, 10, 64)
	if err != nil || end < start {
		return byteRange{}, false
	}
	return byteRange{start: start, length: end - start + 1}, true
}

func s3InvalidRange(e *core.RequestEvent, size int64) error {
	e.Response.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
	return s3Error(e, 416, "InvalidRange", "The requested range is not satisfiable.")
}

func s3Error(e *core.RequestEvent, status int, code, message string) error {
	e.Response.Header().Set("Content-Type", "application/xml")
	e.Response.WriteHeader(status)
	_, _ = e.Response.Write([]byte("<Error><Code>" + code + "</Code><Message>" + message + "</Message></Error>"))
	return nil
}

func s3FromFile(e *core.RequestEvent, resp api.FileResponse) error {
	code := "InternalError"
	status := resp.Status
	switch status {
	case 403:
		code = "AccessDenied"
	case 404:
		code = "NoSuchKey"
	case 409:
		code = "ConditionalRequestConflict"
	case 429:
		code = "SlowDown"
		status = 503
	case 507:
		code = "InsufficientStorage"
	case 503:
		code = "ServiceUnavailable"
	}
	if status < 400 {
		status = 500
	}
	return s3Error(e, status, code, resp.Error)
}

func s3ContentHashError(e *core.RequestEvent) error {
	return s3Error(e, 400, "XAmzContentSHA256Mismatch", "The body does not match the signed content hash.")
}

func s3Status(e *core.RequestEvent, err error) error {
	if errors.Is(err, errContentHash) {
		return s3ContentHashError(e)
	}
	if errors.Is(err, errFileShutdown) {
		return s3Error(e, 503, "ServiceUnavailable", "Server is shutting down.")
	}
	// Refused before staging, like an overdrawn namespace's upload.
	var refused *router.ApiError
	if errors.As(err, &refused) && refused.Status == http.StatusForbidden {
		return s3Error(e, 403, "AccessDenied", refused.Message)
	}
	return s3Error(e, 503, "ServiceUnavailable", "The volume's runner is unavailable.")
}

func writeXML(e *core.RequestEvent, v any) error {
	e.Response.Header().Set("Content-Type", "application/xml")
	e.Response.WriteHeader(http.StatusOK)
	_, _ = e.Response.Write([]byte(xml.Header))
	enc := xml.NewEncoder(e.Response)
	return enc.Encode(v)
}
