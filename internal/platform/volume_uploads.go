package platform

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"time"

	"angelcloud/backend/api"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
)

// Chunked uploads from the file browser. A proxy in front of the console can cap the size of
// one request (Cloudflare refuses bodies over 100 MB on its smaller plans), so when an operator
// sets storage.file_upload_chunk_mb, the console sends a larger file in parts of that size: it
// starts an upload, sends each part as its own request, and completes it. On the runner these
// are the same multipart steps S3 uses: parts are staged under the upload, then joined into a
// staged file and published under the volume lock. Unset, every file goes in one request.

const fileUploadChunkKey = "storage.file_upload_chunk_mb"

// fileUploadChunkMB is the part size the console uses, in MB, or 0 for one request per file.
// Every part but the last must be at least 5 MiB, and a part at most 5 GiB, as in S3.
func fileUploadChunkMB(app core.App) int {
	v, ok := configNumber(app, fileUploadChunkKey)
	if !ok || v <= 0 {
		return 0
	}
	return int(math.Min(5120, math.Max(5, math.Ceil(v))))
}

func (p *Platform) bindVolumeUploads(se *core.ServeEvent) {
	se.Router.POST("/api/volumes/{id}/files/uploads", requireApproved(p.volumeUploadStart)).Bind(apis.RequireAuth("users"), apis.BodyLimit(64<<10))
	se.Router.PUT("/api/volumes/{id}/files/uploads/{upload}/parts/{number}", requireApproved(p.volumeUploadPart)).Bind(apis.RequireAuth("users"), apis.BodyLimit(0))
	se.Router.POST("/api/volumes/{id}/files/uploads/{upload}/complete", requireApproved(p.volumeUploadComplete)).Bind(apis.RequireAuth("users"), apis.BodyLimit(4<<20))
	se.Router.DELETE("/api/volumes/{id}/files/uploads/{upload}", requireApproved(p.volumeUploadAbort)).Bind(apis.RequireAuth("users"))
}

// volumeUploadStart begins a chunked upload to path and returns its upload_id. Without replace,
// a file already at path is a 409, as for a single upload; completing checks again.
func (p *Platform) volumeUploadStart(e *core.RequestEvent) error {
	var body struct {
		Path    string `json:"path"`
		Replace bool   `json:"replace"`
	}
	if err := e.BindBody(&body); err != nil || body.Path == "" {
		return e.BadRequestError("Invalid upload.", nil)
	}
	volume := e.Request.PathValue("id")
	if !body.Replace {
		ctx, cancel := context.WithTimeout(e.Request.Context(), api.FileIdle)
		defer cancel()
		resp, err := p.fileCall(ctx, volume, e.Auth.Id, api.FileRequest{Op: "stat", Path: body.Path})
		if err != nil {
			return err
		}
		if resp.Status == http.StatusOK {
			return e.Error(http.StatusConflict, "A file with this name already exists.", nil)
		}
	}
	return p.runVolumeFile(e, volume, e.Auth.Id, api.FileRequest{Op: "multipart-create", Path: body.Path})
}

// volumeUploadPart streams one part, numbered from 1, to the runner. Its body is raw bytes.
func (p *Platform) volumeUploadPart(e *core.RequestEvent) (result error) {
	n, err := strconv.Atoi(e.Request.PathValue("number"))
	if err != nil || n < 1 || n > 10000 {
		return e.BadRequestError("Part numbers go from 1 to 10000.", nil)
	}
	// As for a single upload: skip the router's replayable reader, which would keep the bytes.
	if replay, ok := e.Request.Body.(*router.RereadableReadCloser); ok {
		e.Request.Body = replay.ReadCloser
	}
	defer func() {
		if result != nil {
			e.Response.Header().Set("Connection", "close")
			_ = http.NewResponseController(e.Response).SetReadDeadline(time.Now())
		}
	}()
	return p.runVolumeFile(e, e.Request.PathValue("id"), e.Auth.Id, api.FileRequest{
		Op: "part", Path: e.Request.URL.Query().Get("path"), UploadID: e.Request.PathValue("upload"), PartNumber: n,
	})
}

// volumeUploadComplete joins the parts, in order, into the file at path.
func (p *Platform) volumeUploadComplete(e *core.RequestEvent) error {
	var body struct {
		Path    string         `json:"path"`
		Replace bool           `json:"replace"`
		Parts   []api.FilePart `json:"parts"`
	}
	if err := e.BindBody(&body); err != nil || body.Path == "" || len(body.Parts) == 0 || len(body.Parts) > 10000 {
		return e.BadRequestError("Invalid upload.", nil)
	}
	return p.runVolumeFile(e, e.Request.PathValue("id"), e.Auth.Id, api.FileRequest{
		Op: "complete", Path: body.Path, UploadID: e.Request.PathValue("upload"), Replace: body.Replace, Parts: body.Parts,
	})
}

// volumeUploadAbort drops a chunked upload and its parts.
func (p *Platform) volumeUploadAbort(e *core.RequestEvent) error {
	return p.runVolumeFile(e, e.Request.PathValue("id"), e.Auth.Id, api.FileRequest{
		Op: "abort", Path: e.Request.URL.Query().Get("path"), UploadID: e.Request.PathValue("upload"),
	})
}

// fileCall runs a browser user's file operation and returns the runner's answer, for a
// handler that needs it before answering: a check, not a transfer.
func (p *Platform) fileCall(ctx context.Context, volume, user string, req api.FileRequest) (api.FileResponse, error) {
	op, err := p.stageFileOp(volume, user, req)
	if err != nil {
		return api.FileResponse{}, err
	}
	h := p.files
	defer func() {
		h.mu.Lock()
		delete(h.ops, op.offer.ID)
		close(op.done)
		h.mu.Unlock()
		h.active.Done()
	}()
	if !p.dispatchFileGRPC(op) {
		return api.FileResponse{Status: 503, Error: "Runner didn't accept the operation. It may need an update."}, nil
	}
	resp, err := p.waitFileResult(ctx, op)
	if err != nil {
		p.cancelFile(op)
	}
	return resp, err
}
