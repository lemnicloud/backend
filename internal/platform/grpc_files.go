package platform

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"slices"
	"strconv"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errFileShutdown = errors.New("shutting down")

func (p *Platform) runnerConnected(id string) bool {
	return p.runnerSrv != nil && p.runnerSrv.broker.current(id) != nil
}

// runnerCan reports whether a runner is connected and said in its hello that it can do this.
func (p *Platform) runnerCan(id string, capability runnerv1.Capability) bool {
	if p.runnerSrv == nil {
		return false
	}
	sess := p.runnerSrv.broker.current(id)
	return sess != nil && slices.Contains(sess.capabilities, capability)
}

func (p *Platform) noteRunnerSeen(id string) {
	if p.files == nil || id == "" {
		return
	}
	p.files.mu.Lock()
	p.files.seen[id] = time.Now()
	p.files.mu.Unlock()
}

func (s *runnerServer) push(ctx context.Context, runnerID string, msg *runnerv1.BackendToRunner) error {
	sess := s.broker.current(runnerID)
	if sess == nil {
		return status.Error(codes.Unavailable, "runner is not connected")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case sess.acks <- msg:
		return nil
	}
}

// dispatchFileGRPC claims the operation for the open control session.
// A failed push finishes as unavailable.
func (p *Platform) dispatchFileGRPC(op *fileOperation) bool {
	if p.runnerSrv == nil {
		return false
	}
	p.files.mu.Lock()
	sess := p.runnerSrv.broker.current(op.runner)
	if sess == nil || op.claimed {
		grpc := op.grpc
		p.files.mu.Unlock()
		return grpc
	}
	op.grpc = true
	op.claimed = true
	p.files.mu.Unlock()

	op.mu.Lock()
	op.generation = sess.generation
	op.nonce = randomHex(16)
	op.ready = make(chan struct{})
	op.result = make(chan api.FileResponse, 1)
	op.toRun = make(chan *runnerv1.TransferBackend, 4)
	op.fromRun = make(chan *runnerv1.TransferRunner, 4)
	op.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := p.runnerSrv.push(ctx, op.runner, &runnerv1.BackendToRunner{Body: &runnerv1.BackendToRunner_FileOperation{FileOperation: fileOpProto(op)}})
	cancel()
	if err != nil {
		deliverFile(op, api.FileResponse{Status: 503, Error: "Runner didn't accept the operation. It may need an update."})
	}
	return true
}

func (p *Platform) replayGRPC(ctx context.Context, sess *controlSession) {
	if p.runnerSrv == nil || sess == nil {
		return
	}
	p.files.mu.Lock()
	var ops []*fileOperation
	for _, op := range p.files.ops {
		if op.runner == sess.runnerID && op.grpc && !op.attached {
			ops = append(ops, op)
		}
	}
	p.files.mu.Unlock()
	for _, op := range ops {
		op.mu.Lock()
		if op.settled {
			op.mu.Unlock()
			continue
		}
		op.generation = sess.generation
		op.mu.Unlock()
		pushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = p.runnerSrv.push(pushCtx, sess.runnerID, &runnerv1.BackendToRunner{Body: &runnerv1.BackendToRunner_FileOperation{FileOperation: fileOpProto(op)}})
		cancel()
	}
	p.shells.mu.Lock()
	var shells []*shellSession
	for _, sh := range p.shells.sessions {
		if sh.runner == sess.runnerID && sh.grpc && !sh.claimed && !sh.closed && sh.user != nil {
			shells = append(shells, sh)
		}
	}
	p.shells.mu.Unlock()
	for _, sh := range shells {
		pushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = p.runnerSrv.push(pushCtx, sess.runnerID, shellPush(sh))
		cancel()
	}
}

func (p *Platform) failGRPCSession(sess *controlSession) {
	if sess == nil || p.files == nil {
		return
	}
	p.files.mu.Lock()
	var ops []*fileOperation
	for _, op := range p.files.ops {
		if op.grpc && op.runner == sess.runnerID {
			ops = append(ops, op)
		}
	}
	p.files.mu.Unlock()
	for _, op := range ops {
		deliverFileIf(op, sess.generation, api.FileResponse{
			Status: 502,
			Error:  "Runner disconnected before the operation completed. Refresh before retrying changes.",
		})
	}
}

func (p *Platform) cancelFile(op *fileOperation) {
	if p.runnerSrv == nil || op == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = p.runnerSrv.push(ctx, op.runner, &runnerv1.BackendToRunner{Body: &runnerv1.BackendToRunner_Cancel{Cancel: &runnerv1.CancelOperation{RequestId: op.offer.ID}}})
}

func (s *runnerServer) acceptFileResult(runnerID string, res *runnerv1.FileResult) {
	if res == nil || res.GetRequestId() == "" {
		return
	}
	s.p.files.mu.Lock()
	op := s.p.files.ops[res.GetRequestId()]
	s.p.files.mu.Unlock()
	if op == nil || op.runner != runnerID || !op.grpc {
		return
	}
	if streamsBody(op.offer.Request.Op) || op.offer.Request.Op == "download" {
		return
	}
	deliverFileIf(op, res.GetSessionGeneration(), fileResponseFromProto(res))
}

// streamsBody reports whether an operation carries a request body to the runner over Transfer:
// a whole-file upload, or one part of a multipart upload (S3, or the file browser's chunks).
// A part copied from another file ("part-copy") has no body.
func streamsBody(op string) bool {
	return op == "upload" || op == "part"
}

func deliverFile(op *fileOperation, resp api.FileResponse) {
	if op == nil || op.result == nil {
		return
	}
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.settled {
		return
	}
	op.settled = true
	op.result <- resp
}

func deliverFileIf(op *fileOperation, generation uint64, resp api.FileResponse) {
	if op == nil || op.result == nil {
		return
	}
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.settled || op.generation != generation {
		return
	}
	op.settled = true
	op.result <- resp
}

func (p *Platform) finishFileGRPC(e *core.RequestEvent, op *fileOperation, req api.FileRequest, control *http.ResponseController, outcome *string) error {
	if streamsBody(req.Op) || req.Op == "download" {
		return p.finishTransfer(e, op, req, control, outcome)
	}
	resp, err := p.waitFileResult(e.Request.Context(), op)
	if err != nil {
		p.cancelFile(op)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return e.Error(503, "Server is shutting down.", nil)
	}
	return writeFileResult(e, control, resp, outcome)
}

func (p *Platform) waitFileResult(ctx context.Context, op *fileOperation) (api.FileResponse, error) {
	select {
	case resp := <-op.result:
		return resp, nil
	case <-ctx.Done():
		return api.FileResponse{}, ctx.Err()
	case <-p.files.stop:
		return api.FileResponse{}, errFileShutdown
	}
}

func (p *Platform) finishTransfer(e *core.RequestEvent, op *fileOperation, req api.FileRequest, control *http.ResponseController, outcome *string) error {
	ctx := e.Request.Context()
	resp, ready, err := p.waitReady(ctx, op)
	if err != nil {
		p.cancelFile(op)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if errors.Is(err, errFileShutdown) {
			return e.Error(503, "Server is shutting down.", nil)
		}
		return e.Error(503, "Runner didn't accept the operation. It may need an update.", nil)
	}
	if !ready {
		return writeFileResult(e, control, resp, outcome)
	}
	if streamsBody(req.Op) {
		return p.pipeUpload(e, op, control, outcome)
	}
	return p.pipeDownload(e, op, req, control, outcome)
}

func (p *Platform) waitReady(ctx context.Context, op *fileOperation) (api.FileResponse, bool, error) {
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	select {
	case <-op.ready:
		return api.FileResponse{}, true, nil
	case resp := <-op.result:
		return resp, false, nil
	case <-timer.C:
		return api.FileResponse{}, false, errFileTimeout
	case <-ctx.Done():
		return api.FileResponse{}, false, ctx.Err()
	case <-p.files.stop:
		return api.FileResponse{}, false, errFileShutdown
	}
}

var errFileTimeout = errors.New("runner attach timed out")

func (p *Platform) pipeUpload(e *core.RequestEvent, op *fileOperation, control *http.ResponseController, outcome *string) error {
	ctx := e.Request.Context()
	body := &fileHTTPReader{ctx: ctx, body: e.Request.Body, control: control}
	sent := make(chan error, 1)
	go func() {
		sent <- copyUpload(ctx, op, body, nil)
	}()
	var resp api.FileResponse
	select {
	case resp = <-op.result:
		body.interrupt()
		<-sent
	case err := <-sent:
		if err != nil {
			p.cancelFile(op)
			return err
		}
		var waitErr error
		resp, waitErr = p.waitFileResult(ctx, op)
		if waitErr != nil {
			p.cancelFile(op)
			return waitErr
		}
	}
	return writeFileResult(e, control, resp, outcome)
}

func copyUpload(ctx context.Context, op *fileOperation, body io.Reader, observe func(int)) error {
	buf := make([]byte, api.FileChunk)
	var off uint64
	for {
		n, err := body.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			if sendErr := sendToRunner(ctx, op, &runnerv1.TransferBackend{Body: &runnerv1.TransferBackend_Chunk{Chunk: &runnerv1.TransferChunk{Offset: off, Data: chunk}}}); sendErr != nil {
				return sendErr
			}
			if observe != nil {
				observe(n)
			}
			off += uint64(n)
		}
		if err == io.EOF {
			return sendToRunner(ctx, op, &runnerv1.TransferBackend{Body: &runnerv1.TransferBackend_End{End: &runnerv1.TransferEnd{TotalBytes: off}}})
		}
		if err != nil {
			return err
		}
	}
}

func sendToRunner(ctx context.Context, op *fileOperation, msg *runnerv1.TransferBackend) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-op.done:
		return errors.New("operation ended")
	case op.toRun <- msg:
		return nil
	}
}

func (p *Platform) pipeDownload(e *core.RequestEvent, op *fileOperation, req api.FileRequest, control *http.ResponseController, outcome *string) error {
	ctx := e.Request.Context()
	header := false
	for {
		select {
		case resp := <-op.result:
			if !header {
				return writeFileResult(e, control, resp, outcome)
			}
			return errors.New("download interrupted")
		case <-ctx.Done():
			p.cancelFile(op)
			return ctx.Err()
		case <-p.files.stop:
			return e.Error(503, "Server is shutting down.", nil)
		case msg := <-op.fromRun:
			if res := msg.GetResult(); res != nil && !res.GetOk() {
				if header {
					return errors.New("download interrupted")
				}
				return writeFileResult(e, control, transferResponse(res), outcome)
			}
			if h := msg.GetHeader(); h != nil {
				if header {
					return e.Error(502, "Invalid runner response.", nil)
				}
				header = true
				e.Response.Header().Set("Content-Length", strconv.FormatInt(h.GetSize(), 10))
				e.Response.Header().Set("Content-Type", "application/octet-stream")
				e.Response.Header().Set("X-Content-Type-Options", "nosniff")
				e.Response.Header().Set("Cache-Control", "no-store")
				name := path.Base(req.Path)
				if name == "." || name == "/" {
					name = "download"
				}
				e.Response.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
				_ = control.SetWriteDeadline(time.Now().Add(api.FileIdle))
				e.Response.WriteHeader(http.StatusOK)
				continue
			}
			if chunk := msg.GetChunk(); chunk != nil {
				if !header {
					return e.Error(502, "Invalid runner response.", nil)
				}
				_ = control.SetWriteDeadline(time.Now().Add(api.FileIdle))
				if _, err := e.Response.Write(chunk.GetData()); err != nil {
					return err
				}
				if f, ok := e.Response.(http.Flusher); ok {
					f.Flush()
				}
				continue
			}
			if msg.GetEnd() != nil {
				*outcome = "completed"
				return nil
			}
		}
	}
}

func writeFileResult(e *core.RequestEvent, control *http.ResponseController, resp api.FileResponse, outcome *string) error {
	if resp.Status < 200 || resp.Status >= 300 {
		if resp.Status < 400 || resp.Status > 599 {
			resp.Status = 500
		}
		if resp.Error == "" {
			resp.Error = "The file operation failed."
		}
		return e.Error(resp.Status, resp.Error, nil)
	}
	*outcome = "completed"
	_ = control.SetWriteDeadline(time.Now().Add(api.FileIdle))
	return e.JSON(http.StatusOK, resp)
}

func (s *runnerServer) Transfer(stream runnerv1.Runner_TransferServer) error {
	runner := runnerFromContext(stream.Context())
	if runner == nil {
		return status.Error(codes.Unauthenticated, "runner authentication required")
	}
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	attach := msg.GetAttach()
	if attach == nil {
		return status.Error(codes.InvalidArgument, "the first message must be attach")
	}
	sess := s.broker.current(runner.Id)
	if sess == nil || attach.GetSessionGeneration() != sess.generation {
		return status.Error(codes.Aborted, "stale session")
	}
	op, err := s.p.takeTransfer(runner.Id, attach)
	if err != nil {
		return err
	}
	if err := stream.Send(&runnerv1.TransferBackend{Body: &runnerv1.TransferBackend_Attached{Attached: &runnerv1.TransferAttached{RequestId: op.offer.ID}}}); err != nil {
		deliverFile(op, api.FileResponse{Status: 502, Error: "Runner disconnected before the operation completed. Refresh before retrying changes."})
		return err
	}
	close(op.ready)
	if attach.GetDirection() == runnerv1.TransferDirection_TRANSFER_DIRECTION_DOWNLOAD {
		return s.pumpDownload(stream, op)
	}
	return s.pumpUpload(stream, op)
}

func (p *Platform) takeTransfer(runnerID string, attach *runnerv1.TransferAttach) (*fileOperation, error) {
	p.files.mu.Lock()
	op := p.files.ops[attach.GetRequestId()]
	if op == nil || op.runner != runnerID || !op.grpc || op.attached {
		p.files.mu.Unlock()
		return nil, status.Error(codes.NotFound, "operation not found")
	}
	p.files.mu.Unlock()
	op.mu.Lock()
	nonce, gen := op.nonce, op.generation
	op.mu.Unlock()
	if nonce == "" || nonce != attach.GetNonce() {
		return nil, status.Error(codes.NotFound, "operation not found")
	}
	if attach.GetSessionGeneration() != gen {
		return nil, status.Error(codes.Aborted, "stale session")
	}
	want := runnerv1.TransferDirection_TRANSFER_DIRECTION_UPLOAD
	switch op.offer.Request.Op {
	case "upload", "part":
	case "download":
		want = runnerv1.TransferDirection_TRANSFER_DIRECTION_DOWNLOAD
	default:
		deliverFile(op, api.FileResponse{Status: 400, Error: "Invalid file operation."})
		return nil, status.Error(codes.FailedPrecondition, "operation is not a transfer")
	}
	if attach.GetDirection() != want {
		deliverFile(op, api.FileResponse{Status: 400, Error: "Invalid runner response."})
		return nil, status.Error(codes.InvalidArgument, "wrong transfer direction")
	}
	var v *core.Record
	var err error
	if op.skipUser {
		v, err = p.app.FindRecordById("volumes", op.offer.Volume)
		if err != nil || !v.GetBool("s3") || v.GetString("status") != "ready" {
			err = apis.NewNotFoundError("", nil)
		}
	} else {
		v, err = p.fileAccess(op.offer.Volume, op.user)
	}
	if err != nil || v.GetString("runner") != runnerID {
		deliverFile(op, api.FileResponse{Status: 404, Error: "Operation no longer authorized."})
		return nil, status.Error(codes.NotFound, "operation not found")
	}
	// The balance can go below zero between staging and the runner picking the transfer up.
	if checkVolumeOverdrawn(p.app, v, op.offer.Request.Op) != nil {
		deliverFile(op, api.FileResponse{Status: 403, Error: namespaceOverdrawnMessage})
		return nil, status.Error(codes.PermissionDenied, "namespace is overdrawn")
	}
	p.files.mu.Lock()
	if op.attached || p.files.ops[attach.GetRequestId()] != op {
		p.files.mu.Unlock()
		return nil, status.Error(codes.NotFound, "operation not found")
	}
	op.attached = true
	p.files.mu.Unlock()
	return op, nil
}

func (s *runnerServer) pumpUpload(stream runnerv1.Runner_TransferServer, op *fileOperation) error {
	draining := false
	for {
		select {
		case <-op.done:
			if !draining {
				deliverFile(op, api.FileResponse{Status: 502, Error: "Runner disconnected before the operation completed. Refresh before retrying changes."})
			}
			return status.Error(codes.Canceled, "operation ended")
		case msg := <-op.toRun:
			if draining || msg == nil {
				continue
			}
			if err := stream.Send(msg); err != nil {
				deliverFile(op, api.FileResponse{Status: 502, Error: "Runner disconnected before the operation completed. Refresh before retrying changes."})
				draining = true
				continue
			}
			if msg.GetEnd() == nil {
				continue
			}
			res, err := stream.Recv()
			if err != nil || res.GetResult() == nil {
				deliverFile(op, api.FileResponse{Status: 502, Error: "Runner disconnected before the operation completed. Refresh before retrying changes."})
				return err
			}
			deliverFile(op, transferResponse(res.GetResult()))
			return nil
		}
	}
}

func (s *runnerServer) pumpDownload(stream runnerv1.Runner_TransferServer, op *fileOperation) error {
	var written uint64
	sawHeader := false
	for {
		msg, err := stream.Recv()
		if err != nil {
			deliverFile(op, api.FileResponse{Status: 502, Error: "Runner disconnected before the operation completed. Refresh before retrying changes."})
			return err
		}
		if res := msg.GetResult(); res != nil && !res.GetOk() {
			deliverFile(op, transferResponse(res))
			return nil
		}
		if h := msg.GetHeader(); h != nil {
			if sawHeader || h.GetSize() < 0 {
				deliverFile(op, api.FileResponse{Status: 502, Error: "Invalid runner response."})
				return status.Error(codes.InvalidArgument, "invalid transfer header")
			}
			sawHeader = true
		}
		if chunk := msg.GetChunk(); chunk != nil {
			if !sawHeader || len(chunk.GetData()) > api.FileChunk || chunk.GetOffset() != written {
				deliverFile(op, api.FileResponse{Status: 502, Error: "Invalid runner response."})
				return status.Error(codes.InvalidArgument, "invalid transfer chunk")
			}
			written += uint64(len(chunk.GetData()))
			chunk.Data = append([]byte(nil), chunk.GetData()...)
		}
		select {
		case <-op.done:
			return status.Error(codes.Canceled, "operation ended")
		case op.fromRun <- msg:
		}
		if msg.GetEnd() != nil {
			return nil
		}
	}
}

func fileOpProto(op *fileOperation) *runnerv1.FileOperation {
	req := op.offer.Request
	page := int32(req.Page)
	if req.Page < 0 || int(page) != req.Page {
		page = 0
	}
	parts := make([]*runnerv1.FilePart, 0, len(req.Parts))
	for _, part := range req.Parts {
		parts = append(parts, &runnerv1.FilePart{Number: int32(part.Number), Etag: part.ETag})
	}
	return &runnerv1.FileOperation{
		RequestId: op.offer.ID, VolumeId: op.offer.Volume, NamespaceId: op.offer.Namespace,
		Op: fileOpEnum(req.Op), Path: req.Path, Destination: req.Destination, Replace: req.Replace,
		Revision: req.Revision, Content: req.Content, Sort: req.Sort, Desc: req.Desc, Page: page,
		Cursor: req.Cursor, DeadlineUnixMs: time.Now().Add(api.FileIdle).UnixMilli(), Nonce: op.nonce,
		Parents: req.Parents, Offset: req.Offset, Length: req.Length, Recursive: req.Recursive,
		Prefix: req.Prefix, Delimiter: req.Delimiter, MaxKeys: int32(req.MaxKeys),
		UploadId: req.UploadID, PartNumber: int32(req.PartNumber), Paths: req.Paths, Parts: parts,
		DestinationVolumeId: req.DestinationVolume,
	}
}

func fileOpEnum(op string) runnerv1.FileOp {
	switch op {
	case "list":
		return runnerv1.FileOp_FILE_OP_LIST
	case "read":
		return runnerv1.FileOp_FILE_OP_READ
	case "write":
		return runnerv1.FileOp_FILE_OP_WRITE
	case "mkdir":
		return runnerv1.FileOp_FILE_OP_MKDIR
	case "create":
		return runnerv1.FileOp_FILE_OP_CREATE
	case "rename":
		return runnerv1.FileOp_FILE_OP_RENAME
	case "move":
		return runnerv1.FileOp_FILE_OP_MOVE
	case "copy":
		return runnerv1.FileOp_FILE_OP_COPY
	case "delete":
		return runnerv1.FileOp_FILE_OP_DELETE
	case "upload":
		return runnerv1.FileOp_FILE_OP_UPLOAD
	case "download":
		return runnerv1.FileOp_FILE_OP_DOWNLOAD
	case "stat":
		return runnerv1.FileOp_FILE_OP_STAT
	case "delete-many":
		return runnerv1.FileOp_FILE_OP_DELETE_MANY
	case "multipart-create":
		return runnerv1.FileOp_FILE_OP_MULTIPART_CREATE
	case "part", "part-copy":
		return runnerv1.FileOp_FILE_OP_PART
	case "complete":
		return runnerv1.FileOp_FILE_OP_COMPLETE
	case "abort":
		return runnerv1.FileOp_FILE_OP_ABORT
	case "list-parts":
		return runnerv1.FileOp_FILE_OP_LIST_PARTS
	case "list-uploads":
		return runnerv1.FileOp_FILE_OP_LIST_UPLOADS
	default:
		return runnerv1.FileOp_FILE_OP_UNSPECIFIED
	}
}

func fileResponseFromProto(res *runnerv1.FileResult) api.FileResponse {
	out := api.FileResponse{
		Status: int(res.GetHttpStatus()), Error: res.GetError(), Total: int(res.GetTotal()),
		Content: res.GetContent(), Revision: res.GetRevision(), Size: res.GetSize(), Next: res.GetNext(),
		ETag: res.GetEtag(), UploadID: res.GetUploadId(), Modified: time.UnixMilli(res.GetModifiedUnixMs()),
	}
	for _, part := range res.GetParts() {
		out.Parts = append(out.Parts, api.FilePart{Number: int(part.GetNumber()), ETag: part.GetEtag()})
	}
	if out.Error == "" && out.Status >= 400 {
		out.Error = res.GetMessage()
	}
	if out.Status == 0 {
		if out.Error == "" && res.GetCompleted() {
			out.Status = 200
		} else {
			out.Status = 500
		}
	}
	for _, entry := range res.GetEntries() {
		out.Entries = append(out.Entries, api.FileEntry{
			Name: entry.GetName(), Type: entry.GetType(), Size: entry.GetSize(),
			Modified: time.UnixMilli(entry.GetModifiedUnixMs()),
		})
	}
	return out
}

func transferResponse(res *runnerv1.TransferResult) api.FileResponse {
	if res == nil {
		return api.FileResponse{Status: 502, Error: "Runner disconnected before the operation completed. Refresh before retrying changes."}
	}
	if res.GetOk() {
		return api.FileResponse{Status: 200, ETag: res.GetEtag(), Size: res.GetSize()}
	}
	msg := res.GetMessage()
	if msg == "" {
		msg = "The file operation failed."
	}
	code := 502
	switch res.GetReason() {
	case runnerv1.ErrorReason_ERROR_REASON_NOT_FOUND:
		code = 404
	case runnerv1.ErrorReason_ERROR_REASON_INVALID_ARGUMENT:
		code = 400
	case runnerv1.ErrorReason_ERROR_REASON_FAILED_PRECONDITION:
		code = 409
	case runnerv1.ErrorReason_ERROR_REASON_RESOURCE_EXHAUSTED:
		code = 507
	case runnerv1.ErrorReason_ERROR_REASON_PERMISSION_DENIED:
		code = 403
	case runnerv1.ErrorReason_ERROR_REASON_CANCELLED:
		code = 499
	}
	return api.FileResponse{Status: code, Error: msg}
}
