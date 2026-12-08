package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fileHTTPResult struct {
	status int
	body   []byte
	err    error
}

func TestVolumeFileBridge(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)
	svc, _, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err = app.Save(runner); err != nil {
		t.Fatal(err)
	}
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	volume := mustCreate(t, app, "volumes", map[string]any{"namespace": svc.GetString("namespace"), "pool": tierPool(app, tier), "name": "files", "size_mb": 1024})
	volume, err = app.FindRecordById("volumes", volume.Id)
	if err != nil {
		t.Fatal(err)
	}
	volume.Set("status", "ready")
	volume.Set("s3", true)
	if err = app.Save(volume); err != nil {
		t.Fatal(err)
	}
	user, err := app.FindFirstRecordByData("users", "handle", "erin")
	if err != nil {
		t.Fatal(err)
	}
	stranger, _ := newUser(t, app, "strangerfiles")
	viewer, _ := newUser(t, app, "viewerfiles")
	mustCreate(t, app, "namespace_members", map[string]any{"namespace": volume.GetString("namespace"), "user": viewer.Id, "role": "viewer"})
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	request := func(ctx context.Context, method, url, auth string, body io.Reader) fileHTTPResult {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		r, _ := http.NewRequestWithContext(ctx, method, srv.URL+url, body)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		r.Header.Set("Content-Type", "application/json")
		resp, e := http.DefaultClient.Do(r)
		if e != nil {
			return fileHTTPResult{err: e}
		}
		defer resp.Body.Close()
		b, e := io.ReadAll(resp.Body)
		return fileHTTPResult{resp.StatusCode, b, e}
	}
	base := "/api/volumes/" + volume.Id + "/files"
	for _, auth := range []string{"", userToken(t, app, "strangerfiles"), userToken(t, app, "viewerfiles")} {
		res := request(context.Background(), "POST", base, auth, strings.NewReader(`{"op":"list"}`))
		if res.status != 401 && res.status != 404 {
			t.Fatalf("unauthorized files: %d %s", res.status, res.body)
		}
	}
	if _, err = p.fileAccess(volume.Id, stranger.Id); err == nil {
		t.Fatal("cross namespace access")
	}
	if _, err = p.fileAccess(volume.Id, viewer.Id); err == nil {
		t.Fatal("viewer access")
	}
	res := request(context.Background(), "POST", base, token, strings.NewReader(`{"op":"list"}`))
	if res.status != 503 || !bytes.Contains(res.body, []byte("runner update")) {
		t.Fatalf("old runner: %d %s", res.status, res.body)
	}
	client := dialRunner(t, p)
	auth, err := client.Authenticate(context.Background(), &runnerv1.AuthenticateRequest{Name: "vm1", Secret: "0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := client.Connect(runnerCtx(t, auth.GetAccessToken()))
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Hello{Hello: &runnerv1.Hello{ProtocolVersions: []uint32{1}}}}); err != nil {
		t.Fatal(err)
	}
	welcome := recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetWelcome() != nil }).GetWelcome()
	_ = recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetSnapshot() != nil })
	nextOp := func(t *testing.T, want runnerv1.FileOp) *runnerv1.FileOperation {
		t.Helper()
		return recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool {
			return msg.GetFileOperation().GetOp() == want
		}).GetFileOperation()
	}
	finishUpload := func(t *testing.T, op *runnerv1.FileOperation, ok bool) int {
		t.Helper()
		up, err := client.Transfer(runnerCtx(t, auth.GetAccessToken()))
		if err != nil {
			t.Fatal(err)
		}
		if err := up.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
			RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(),
			Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_UPLOAD, Nonce: op.GetNonce(),
		}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := up.Recv(); err != nil {
			t.Fatal(err)
		}
		total := 0
		for {
			msg, err := up.Recv()
			if err != nil {
				t.Fatal(err)
			}
			if chunk := msg.GetChunk(); chunk != nil {
				if len(chunk.GetData()) > api.FileChunk {
					t.Fatal("unbounded chunk")
				}
				total += len(chunk.GetData())
			}
			if msg.GetEnd() != nil {
				break
			}
		}
		reason := runnerv1.ErrorReason_ERROR_REASON_UNSPECIFIED
		if !ok {
			reason = runnerv1.ErrorReason_ERROR_REASON_FAILED_PRECONDITION
		}
		if err := up.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Result{Result: &runnerv1.TransferResult{
			RequestId: op.GetRequestId(), Ok: ok, Reason: reason, Message: "Destination already exists.",
		}}}); err != nil {
			t.Fatal(err)
		}
		return total
	}
	t.Run("listing round trip", func(t *testing.T) {
		done := make(chan fileHTTPResult, 1)
		go func() {
			done <- request(context.Background(), "POST", base, token, strings.NewReader(`{"op":"list","path":"folder"}`))
		}()
		op := nextOp(t, runnerv1.FileOp_FILE_OP_LIST)
		if op.GetVolumeId() != volume.Id || op.GetPath() != "folder" {
			t.Fatalf("op = %+v", op)
		}
		if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_FileResult{FileResult: &runnerv1.FileResult{
			RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(), Completed: true, HttpStatus: 200,
			Entries: []*runnerv1.FileEntryResult{{Name: "file.txt", Type: "file"}}, Total: 1,
		}}}); err != nil {
			t.Fatal(err)
		}
		res := <-done
		if res.status != 200 || !bytes.Contains(res.body, []byte("file.txt")) {
			t.Fatalf("response: %+v", res)
		}
	})
	t.Run("upload above default request limit", func(t *testing.T) {
		const size = 35 << 20
		done := make(chan fileHTTPResult, 1)
		go func() {
			done <- request(context.Background(), "PUT", base+"/upload?path=large.bin", token, io.LimitReader(zeroFileReader{}, size))
		}()
		op := nextOp(t, runnerv1.FileOp_FILE_OP_UPLOAD)
		if total := finishUpload(t, op, true); total != size {
			t.Fatalf("upload size %d", total)
		}
		res := <-done
		if res.status != 200 {
			t.Fatalf("upload: %d %s", res.status, res.body)
		}
	})
	t.Run("upload conflict", func(t *testing.T) {
		done := make(chan fileHTTPResult, 1)
		go func() {
			done <- request(context.Background(), "PUT", base+"/upload?path=exists.bin", token, strings.NewReader("nope"))
		}()
		op := nextOp(t, runnerv1.FileOp_FILE_OP_UPLOAD)
		finishUpload(t, op, false)
		res := <-done
		if res.err != nil || res.status != 409 {
			t.Fatalf("conflict: %+v", res)
		}
	})
	t.Run("download one use and expired tickets", func(t *testing.T) {
		res := request(context.Background(), "POST", base+"/download", token, strings.NewReader(`{"path":"file.txt"}`))
		var ticket struct {
			URL string `json:"url"`
		}
		if err = json.Unmarshal(res.body, &ticket); err != nil {
			t.Fatal(err)
		}
		done := make(chan fileHTTPResult, 1)
		go func() { done <- request(context.Background(), "GET", ticket.URL, "", nil) }()
		op := nextOp(t, runnerv1.FileOp_FILE_OP_DOWNLOAD)
		down, err := client.Transfer(runnerCtx(t, auth.GetAccessToken()))
		if err != nil {
			t.Fatal(err)
		}
		if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
			RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(),
			Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_DOWNLOAD, Nonce: op.GetNonce(),
		}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := down.Recv(); err != nil {
			t.Fatal(err)
		}
		if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Header{Header: &runnerv1.TransferHeader{Size: 5}}}); err != nil {
			t.Fatal(err)
		}
		if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Chunk{Chunk: &runnerv1.TransferChunk{Data: []byte("hello")}}}); err != nil {
			t.Fatal(err)
		}
		if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_End{End: &runnerv1.TransferEnd{TotalBytes: 5}}}); err != nil {
			t.Fatal(err)
		}
		res = <-done
		if res.status != 200 || string(res.body) != "hello" {
			t.Fatalf("download: %d %s", res.status, res.body)
		}
		res = request(context.Background(), "GET", ticket.URL, "", nil)
		if res.status != 404 {
			t.Fatal("ticket replay accepted")
		}
		p.files.mu.Lock()
		p.files.tickets["expired"] = fileTicket{user.Id, volume.Id, "file.txt", time.Now().Add(-time.Second)}
		p.files.mu.Unlock()
		res = request(context.Background(), "GET", "/api/volume-files/download/expired", "", nil)
		if res.status != 404 {
			t.Fatal("expired ticket accepted")
		}
	})
	t.Run("ticket rechecks permission", func(t *testing.T) {
		p.files.mu.Lock()
		p.files.tickets["revoked"] = fileTicket{viewer.Id, volume.Id, "file.txt", time.Now().Add(time.Minute)}
		p.files.mu.Unlock()
		res := request(context.Background(), "GET", "/api/volume-files/download/revoked", "", nil)
		if res.status != 404 {
			t.Fatalf("revoked ticket: %d", res.status)
		}
	})
	t.Run("wrong runner cannot attach", func(t *testing.T) {
		other := mustCreate(t, app, "runners", map[string]any{"name": "otherfiles", "pool": runner.GetString("pool"), "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
		otherAuth, err := client.Authenticate(context.Background(), &runnerv1.AuthenticateRequest{Name: "otherfiles", Secret: "0123456789abcdef"})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan fileHTTPResult, 1)
		go func() {
			done <- request(context.Background(), "PUT", base+"/upload?path=owned.bin", token, strings.NewReader("x"))
		}()
		op := nextOp(t, runnerv1.FileOp_FILE_OP_UPLOAD)
		bad, err := client.Transfer(runnerCtx(t, otherAuth.GetAccessToken()))
		if err != nil {
			t.Fatal(err)
		}
		if err := bad.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
			RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(),
			Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_UPLOAD, Nonce: op.GetNonce(),
		}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := bad.Recv(); status.Code(err) != codes.Aborted && status.Code(err) != codes.NotFound {
			t.Fatalf("wrong runner attach: %v", err)
		}
		_ = other
		finishUpload(t, op, true)
		if res := <-done; res.status != 200 {
			t.Fatalf("owner upload: %+v", res)
		}
	})
	t.Run("assignment checked again at attachment", func(t *testing.T) {
		other, err := app.FindFirstRecordByData("runners", "name", "otherfiles")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan fileHTTPResult, 1)
		go func() {
			done <- request(context.Background(), "PUT", base+"/upload?path=moved.bin", token, strings.NewReader("x"))
		}()
		op := nextOp(t, runnerv1.FileOp_FILE_OP_UPLOAD)
		volume.Set("runner", other.Id)
		if err := app.Save(volume); err != nil {
			t.Fatal(err)
		}
		moved, err := client.Transfer(runnerCtx(t, auth.GetAccessToken()))
		if err != nil {
			t.Fatal(err)
		}
		if err := moved.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
			RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(),
			Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_UPLOAD, Nonce: op.GetNonce(),
		}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := moved.Recv(); status.Code(err) != codes.NotFound {
			t.Fatalf("moved volume attach: %v", err)
		}
		res := <-done
		volume.Set("runner", runner.Id)
		if err := app.Save(volume); err != nil {
			t.Fatal(err)
		}
		if res.status != 404 {
			t.Fatalf("moved volume response: %+v", res)
		}
	})
	t.Run("cancelled requests release pending operations", func(t *testing.T) {
		reqCtx, stop := context.WithCancel(context.Background())
		defer stop()
		done := make(chan fileHTTPResult, 1)
		go func() { done <- request(reqCtx, "POST", base, token, strings.NewReader(`{"op":"list"}`)) }()
		_ = nextOp(t, runnerv1.FileOp_FILE_OP_LIST)
		stop()
		<-done
		deadline := time.Now().Add(2 * time.Second)
		for {
			p.files.mu.Lock()
			count := len(p.files.ops)
			p.files.mu.Unlock()
			if count == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("cancelled operation retained")
			}
			time.Sleep(time.Millisecond)
		}
	})
	t.Run("operations outlive server absolute deadlines", func(t *testing.T) {
		short := httptest.NewUnstartedServer(srv.Config.Handler)
		short.Config.ReadTimeout = 30 * time.Millisecond
		short.Config.WriteTimeout = 30 * time.Millisecond
		short.Start()
		defer short.Close()
		done := make(chan fileHTTPResult, 1)
		go func() {
			r, _ := http.NewRequest("POST", short.URL+base, strings.NewReader(`{"op":"list"}`))
			r.Header.Set("Authorization", token)
			r.Header.Set("Content-Type", "application/json")
			res, e := http.DefaultClient.Do(r)
			if e != nil {
				done <- fileHTTPResult{err: e}
				return
			}
			defer res.Body.Close()
			b, e := io.ReadAll(res.Body)
			done <- fileHTTPResult{res.StatusCode, b, e}
		}()
		op := nextOp(t, runnerv1.FileOp_FILE_OP_LIST)
		time.Sleep(100 * time.Millisecond)
		if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_FileResult{FileResult: &runnerv1.FileResult{
			RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(), Completed: true, HttpStatus: 200,
		}}}); err != nil {
			t.Fatal(err)
		}
		res := <-done
		if res.err != nil || res.status != 200 {
			t.Fatalf("absolute deadline cut off operation: %+v", res)
		}
	})
	t.Run("unready and non-s3 volumes reject file access", func(t *testing.T) {
		v, e := app.FindRecordById("volumes", volume.Id)
		if e != nil {
			t.Fatal(e)
		}
		v.Set("status", "pending")
		if e = app.Save(v); e != nil {
			t.Fatal(e)
		}
		if _, e = p.fileAccess(volume.Id, user.Id); e == nil {
			t.Fatal("pending volume allowed")
		}
		v, e = app.FindRecordById("volumes", volume.Id)
		if e != nil {
			t.Fatal(e)
		}
		v.Set("status", "ready")
		v.Set("desired_state", "deleted")
		if e = app.Save(v); e != nil {
			t.Fatal(e)
		}
		if _, e = p.fileAccess(volume.Id, user.Id); e == nil {
			t.Fatal("deleting volume allowed")
		}
		v.Set("desired_state", "present")
		v.Set("s3", false)
		if e = app.Save(v); e != nil {
			t.Fatal(e)
		}
		if _, e = p.fileAccess(volume.Id, user.Id); e == nil {
			t.Fatal("file browser allowed without s3")
		}
	})

}

type zeroFileReader struct{}

func (zeroFileReader) Read(b []byte) (int, error) { clear(b); return len(b), nil }
