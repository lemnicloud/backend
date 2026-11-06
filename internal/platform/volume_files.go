package platform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"slices"
	"strconv"
	"sync"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"github.com/coder/websocket"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

type fileOperation struct {
	offer      api.FileOffer
	user       string
	runner     string
	claimed    bool
	attached   bool
	conn       chan *websocket.Conn
	done       chan struct{}
	grpc       bool
	nonce      string
	generation uint64
	ready      chan struct{}
	result     chan api.FileResponse
	toRun      chan *runnerv1.TransferBackend
	fromRun    chan *runnerv1.TransferRunner
	mu         sync.Mutex
	settled    bool
}
type fileTicket struct {
	user, volume, path string
	expires            time.Time
}
type fileHub struct {
	stop    chan struct{}
	active  sync.WaitGroup
	mu      sync.Mutex
	ops     map[string]*fileOperation
	wake    map[string]chan struct{}
	seen    map[string]time.Time
	tickets map[string]fileTicket
}

func newFileHub() *fileHub {
	return &fileHub{stop: make(chan struct{}), ops: map[string]*fileOperation{}, wake: map[string]chan struct{}{}, seen: map[string]time.Time{}, tickets: map[string]fileTicket{}}
}
func fileID() string {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func (h *fileHub) signalLocked(r string) chan struct{} {
	ch := h.wake[r]
	if ch == nil {
		ch = make(chan struct{}, 1)
		h.wake[r] = ch
	}
	return ch
}
func (p *Platform) bindFileRoutes(se *core.ServeEvent) {
	se.Router.POST("/api/volumes/{id}/files", p.volumeFiles).Bind(apis.RequireAuth("users"), apis.BodyLimit(16<<20))
	se.Router.PUT("/api/volumes/{id}/files/upload", requireVerified(p.volumeFileUpload)).Bind(apis.RequireAuth("users"), apis.BodyLimit(0))
	se.Router.POST("/api/volumes/{id}/files/download", p.volumeDownloadTicket).Bind(apis.RequireAuth("users"))
	se.Router.GET("/api/volume-files/download/{ticket}", p.volumeFileDownload)
}
func (p *Platform) fileAccess(volume, user string) (*core.Record, error) {
	v, err := p.app.FindRecordById("volumes", volume)
	if err != nil {
		return nil, apis.NewNotFoundError("Volume not found.", nil)
	}
	ns, err := p.app.FindRecordById("namespaces", v.GetString("namespace"))
	if err != nil || !slices.Contains(ns.GetStringSlice("writers"), user) {
		return nil, apis.NewNotFoundError("Volume not found.", nil)
	}
	if v.GetString("status") != "ready" || v.GetString("desired_state") == "deleted" {
		return nil, apis.NewBadRequestError("This volume isn't ready for file access.", nil)
	}
	return v, nil
}
func validFileOp(op string) bool {
	return slices.Contains([]string{"list", "read", "write", "mkdir", "create", "rename", "move", "copy", "delete"}, op)
}
func (p *Platform) volumeFiles(e *core.RequestEvent) error {
	var req api.FileRequest
	if err := e.BindBody(&req); err != nil || !validFileOp(req.Op) {
		return e.BadRequestError("Invalid file operation.", nil)
	}
	if req.Op != "list" && req.Op != "read" {
		if !e.Auth.GetBool("verified") {
			return e.ForbiddenError("Verify your email before changing files.", nil)
		}
	}
	return p.runVolumeFile(e, e.Request.PathValue("id"), e.Auth.Id, req)
}
func (p *Platform) volumeFileUpload(e *core.RequestEvent) (result error) {
	// The router's replayable reader copies data to memory/temp disk. Uploads
	// must bypass it; no file bytes are retained by the control plane.
	if replay, ok := e.Request.Body.(*router.RereadableReadCloser); ok {
		e.Request.Body = replay.ReadCloser
	}
	defer func() {
		if result != nil {
			e.Response.Header().Set("Connection", "close")
			_ = http.NewResponseController(e.Response).SetReadDeadline(time.Now())
		}
	}()
	return p.runVolumeFile(e, e.Request.PathValue("id"), e.Auth.Id, api.FileRequest{Op: "upload", Path: e.Request.URL.Query().Get("path"), Replace: e.Request.URL.Query().Get("replace") == "true"})
}

func (p *Platform) volumeDownloadTicket(e *core.RequestEvent) error {
	if _, err := p.fileAccess(e.Request.PathValue("id"), e.Auth.Id); err != nil {
		return err
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Invalid download.", nil)
	}
	h := p.files
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, t := range h.tickets {
		if time.Now().After(t.expires) {
			delete(h.tickets, id)
		}
	}
	if len(h.tickets) >= 1000 {
		return e.Error(429, "Too many pending downloads.", nil)
	}
	id := fileID()
	h.tickets[id] = fileTicket{e.Auth.Id, e.Request.PathValue("id"), body.Path, time.Now().Add(time.Minute)}
	return e.JSON(200, map[string]string{"url": "/api/volume-files/download/" + id})
}
func (p *Platform) volumeFileDownload(e *core.RequestEvent) error {
	defer func() { e.Request.URL.Path = "/api/volume-files/download/[redacted]"; e.Request.URL.RawQuery = "" }()
	e.Response.Header().Set("Cache-Control", "no-store")
	e.Response.Header().Set("Referrer-Policy", "no-referrer")
	h := p.files
	h.mu.Lock()
	t, ok := h.tickets[e.Request.PathValue("ticket")]
	delete(h.tickets, e.Request.PathValue("ticket"))
	h.mu.Unlock()
	if !ok || time.Now().After(t.expires) {
		return e.NotFoundError("Download expired. Start it again.", nil)
	}
	if _, err := p.app.FindRecordById("users", t.user); err != nil {
		return e.NotFoundError("Download expired.", nil)
	}
	return p.runVolumeFile(e, t.volume, t.user, api.FileRequest{Op: "download", Path: t.path})
}

// stageFileOp authorizes a browser file request and queues it for the volume's runner.
// On success the caller owns the operation: it must drop the active count, delete the
// operation, and close its done channel when the browser request ends.
func (p *Platform) stageFileOp(volume, user string, req api.FileRequest) (*fileOperation, error) {
	v, err := p.fileAccess(volume, user)
	if err != nil {
		return nil, err
	}
	r := v.GetString("runner")
	runner, err := p.app.FindRecordById("runners", r)
	if err != nil || !fresh(runner) {
		return nil, apis.NewApiError(503, "The volume's runner is unavailable.", nil)
	}
	h := p.files
	h.mu.Lock()
	defer h.mu.Unlock()
	if time.Since(h.seen[r]) > 75*time.Second && !p.runnerConnected(r) {
		return nil, apis.NewApiError(503, "File manager unavailable: runner update required or runner reconnecting.", nil)
	}
	count := 0
	for _, op := range h.ops {
		if op.runner == r {
			count++
		}
	}
	if count >= 16 {
		return nil, apis.NewApiError(429, "Runner is busy. Try again shortly.", nil)
	}
	select {
	case <-h.stop:
		return nil, apis.NewApiError(503, "Server is shutting down.", nil)
	default:
	}
	op := &fileOperation{offer: api.FileOffer{ID: fileID(), Volume: volume, Namespace: v.GetString("namespace"), Request: req}, user: user, runner: r, conn: make(chan *websocket.Conn, 1), done: make(chan struct{})}
	h.active.Add(1)
	h.ops[op.offer.ID] = op
	select {
	case h.signalLocked(r) <- struct{}{}:
	default:
	}
	return op, nil
}

func (p *Platform) runVolumeFile(e *core.RequestEvent, volume, user string, req api.FileRequest) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	// PocketBase's server has five-minute absolute read/write deadlines. This
	// route uses sliding inactivity limits instead, without changing other APIs.
	responseControl := http.NewResponseController(e.Response)
	_ = responseControl.SetWriteDeadline(time.Time{})
	_ = responseControl.SetReadDeadline(time.Time{})
	if req.Op == "upload" {
		_ = responseControl.EnableFullDuplex()
	}
	op, err := p.stageFileOp(volume, user, req)
	if err != nil {
		return err
	}
	h := p.files
	defer h.active.Done()
	started := time.Now()
	outcome := "failed"
	defer func() {
		h.mu.Lock()
		delete(h.ops, op.offer.ID)
		close(op.done)
		h.mu.Unlock()
		p.app.Logger().Info("volume file operation", "user", user, "volume", volume, "action", req.Op, "outcome", outcome, "duration", time.Since(started).String())
	}()
	if p.dispatchFileGRPC(op) {
		return p.finishFileGRPC(e, op, req, responseControl, &outcome)
	}
	var conn *websocket.Conn
	select {
	case <-h.stop:
		return e.Error(503, "Server is shutting down.", nil)
	case conn = <-op.conn:
	case <-time.After(20 * time.Second):
		return e.Error(503, "Runner didn't accept the operation. It may need an update.", nil)
	case <-e.Request.Context().Done():
		return e.Request.Context().Err()
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancel(e.Request.Context())
	var body *fileHTTPReader
	var uploadDone chan struct{}
	defer func() {
		cancel()
		if body != nil {
			body.interrupt()
			<-uploadDone
		}
	}()
	go func() {
		select {
		case <-h.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	wire := &api.FileWire{Conn: websocket.NetConn(ctx, conn, websocket.MessageBinary)}
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if wire.Write(api.FileHeartbeat, nil) != nil {
					return
				}
			}
		}
	}()
	if req.Op == "upload" {
		body = &fileHTTPReader{ctx: ctx, body: e.Request.Body, control: responseControl}
		uploadDone = make(chan struct{})
		go func() {
			defer close(uploadDone)
			if err := wire.Send(body); err != nil {
				conn.CloseNow()
			}
		}()
	}
	var response api.FileResponse
	for {
		kind, b, err := wire.Read()
		if err != nil {
			return e.Error(502, "Runner disconnected before the operation completed. Refresh before retrying changes.", nil)
		}
		if kind == api.FileHeartbeat {
			continue
		}
		if kind != api.FileMeta || json.Unmarshal(b, &response) != nil {
			return e.Error(502, "Invalid runner response.", nil)
		}
		break
	}
	if response.Status < 200 || response.Status >= 300 {
		if response.Status < 400 || response.Status > 599 {
			response.Status = 500
		}
		return e.Error(response.Status, response.Error, nil)
	}
	if req.Op != "download" {
		outcome = "completed"
		_ = responseControl.SetWriteDeadline(time.Now().Add(api.FileIdle))
		return e.JSON(200, response)
	}
	e.Response.Header().Set("Content-Length", strconv.FormatInt(response.Size, 10))
	e.Response.Header().Set("Content-Type", "application/octet-stream")
	e.Response.Header().Set("X-Content-Type-Options", "nosniff")
	e.Response.Header().Set("Cache-Control", "no-store")
	e.Response.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(req.Path)}))
	_ = responseControl.SetWriteDeadline(time.Now().Add(api.FileIdle))
	e.Response.WriteHeader(200)
	for {
		kind, b, err := wire.Read()
		if err != nil {
			return fmt.Errorf("download interrupted: %w", err)
		}
		switch kind {
		case api.FileData:
			_ = responseControl.SetWriteDeadline(time.Now().Add(api.FileIdle))
			if _, err = e.Response.Write(b); err != nil {
				return err
			}
			if f, ok := e.Response.(http.Flusher); ok {
				f.Flush()
			}
		case api.FileEnd:
			outcome = "completed"
			return nil
		case api.FileMeta:
			return fmt.Errorf("download interrupted by runner")
		}
	}
}
func (p *Platform) filePoll(e *core.RequestEvent) error {
	offer, err := p.nextFileOffer(e.Request.Context(), e.Auth.Id)
	if err != nil {
		return err
	}
	if offer == nil {
		return e.NoContent(204)
	}
	return e.JSON(200, offer)
}

// nextFileOffer waits for a file operation queued for this runner.
// A nil offer means the wait ended with nothing to run. The runner's poll
// also marks it recently seen, which is what lets browsers dispatch work.
func (p *Platform) nextFileOffer(ctx context.Context, runnerID string) (*api.FileOffer, error) {
	h := p.files
	deadline := time.NewTimer(50 * time.Second)
	defer deadline.Stop()
	for {
		h.mu.Lock()
		h.seen[runnerID] = time.Now()
		ch := h.signalLocked(runnerID)
		var found *fileOperation
		for _, op := range h.ops {
			if op.runner == runnerID && !op.claimed {
				op.claimed = true
				found = op
				break
			}
		}
		h.mu.Unlock()
		if found != nil {
			offer := found.offer
			return &offer, nil
		}
		select {
		case <-ch:
		case <-h.stop:
			return nil, nil
		case <-deadline.C:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// takeFileAttach marks one claimed operation attached, after checking the
// volume is still assigned to this runner. A failed check leaves it attached
// so the browser side fails closed instead of running against a stale grant.
func (p *Platform) takeFileAttach(runnerID, opID string) (*fileOperation, error) {
	h := p.files
	h.mu.Lock()
	op := h.ops[opID]
	if op == nil || op.runner != runnerID || !op.claimed || op.attached {
		h.mu.Unlock()
		return nil, apis.NewNotFoundError("Operation not found.", nil)
	}
	op.attached = true
	h.mu.Unlock()
	v, err := p.fileAccess(op.offer.Volume, op.user)
	if err != nil || v.GetString("runner") != runnerID {
		return nil, apis.NewNotFoundError("Operation no longer authorized.", nil)
	}
	return op, nil
}

func (p *Platform) fileRunner(e *core.RequestEvent) error {
	op, err := p.takeFileAttach(e.Auth.Id, e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	h := p.files
	conn, err := websocket.Accept(e.Response, e.Request, nil)
	if err != nil {
		return nil
	}
	defer conn.CloseNow()
	conn.SetReadLimit(128 << 10)
	h.mu.Lock()
	active := h.ops[op.offer.ID] == op
	if active {
		op.conn <- conn
	}
	h.mu.Unlock()
	if !active {
		conn.CloseNow()
		return nil
	}
	select {
	case <-op.done:
	case <-e.Request.Context().Done():
		conn.CloseNow()
	}
	return nil
}

// fileHTTPReader turns the HTTP server's absolute upload deadline into a sliding
// read deadline and interrupts a blocked body read when the operation ends.
type fileHTTPReader struct {
	finished bool
	ctx      context.Context
	body     io.Reader
	control  *http.ResponseController
	mu       sync.Mutex
}

func (r *fileHTTPReader) Read(b []byte) (int, error) {
	r.mu.Lock()
	if e := r.ctx.Err(); e != nil {
		r.mu.Unlock()
		return 0, e
	}
	_ = r.control.SetReadDeadline(time.Now().Add(api.FileIdle))
	r.mu.Unlock()
	n, err := r.body.Read(b)
	if err != nil {
		r.mu.Lock()
		r.finished = true
		r.mu.Unlock()
	}
	return n, err
}
func (r *fileHTTPReader) interrupt() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.finished {
		_ = r.control.SetReadDeadline(time.Now())
	}
}
