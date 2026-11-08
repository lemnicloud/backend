package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// stallBody returns data once, then blocks until gate is closed.
type stallBody struct {
	rest []byte
	gate <-chan struct{}
}

func (b *stallBody) Read(p []byte) (int, error) {
	if len(b.rest) > 0 {
		n := copy(p, b.rest)
		b.rest = b.rest[n:]
		return n, nil
	}
	<-b.gate
	return 0, io.ErrUnexpectedEOF
}

// shortResponse accepts limit bytes of one write, then returns an error.
type shortResponse struct {
	hdr   http.Header
	limit int
	wrote int
}

func (w *shortResponse) Header() http.Header {
	if w.hdr == nil {
		w.hdr = http.Header{}
	}
	return w.hdr
}

func (w *shortResponse) WriteHeader(int) {}

func (w *shortResponse) Write(p []byte) (int, error) {
	room := w.limit - w.wrote
	if room < 0 {
		room = 0
	}
	if len(p) > room {
		w.wrote += room
		return room, io.ErrShortWrite
	}
	w.wrote += len(p)
	return len(p), nil
}

func TestS3TransferBytes(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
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
	mustCreate(t, app, "platform_config", map[string]any{"key": "storage.domain", "scope": "global", "value": "s3.test"})
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	volume := readyVolume(t, app, ns.Id, tierPool(app, tier), "files", true, false)
	otherUser, err := newUser(t, app, "mallory")
	if err != nil {
		t.Fatal(err)
	}
	otherNS, err := app.FindFirstRecordByData("namespaces", "personal_for", otherUser.Id)
	if err != nil {
		t.Fatal(err)
	}
	other := readyVolume(t, app, otherNS.Id, tierPool(app, tier), "files", true, false)
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	keyRes := jsonRequest(t, srv.URL, "POST", "/api/namespaces/"+ns.Id+"/secrets", token, `{"kind":"s3","name":"laptop"}`)
	if keyRes.status != 200 {
		t.Fatalf("create key: %d %s", keyRes.status, keyRes.body)
	}
	var created struct {
		Access string `json:"access_key_id"`
		Secret string `json:"secret"`
	}
	if err = json.Unmarshal(keyRes.body, &created); err != nil {
		t.Fatal(err)
	}

	host := ns.GetString("slug") + ".s3.test"
	call := func(method, path, body string, sign bool, extra func(*http.Request)) fileHTTPResult {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		if extra != nil {
			extra(req)
		}
		if sign {
			signS3(req, created.Access, created.Secret, time.Now().UTC())
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return fileHTTPResult{resp.StatusCode, b, nil}
	}
	async := func(method, path, body string, sign bool, extra func(*http.Request)) <-chan fileHTTPResult {
		ch := make(chan fileHTTPResult, 1)
		go func() { ch <- call(method, path, body, sign, extra) }()
		return ch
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
	reply := func(op *runnerv1.FileOperation, result *runnerv1.FileResult) {
		t.Helper()
		result.RequestId = op.GetRequestId()
		result.SessionGeneration = welcome.GetGeneration()
		result.Completed = true
		if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_FileResult{FileResult: result}}); err != nil {
			t.Fatal(err)
		}
	}
	next := func(want runnerv1.FileOp) *runnerv1.FileOperation {
		t.Helper()
		return recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool {
			return msg.GetFileOperation().GetOp() == want
		}).GetFileOperation()
	}
	acceptUpload := func(op *runnerv1.FileOperation) []byte {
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
		var data []byte
		for {
			msg, err := up.Recv()
			if err != nil {
				t.Fatal(err)
			}
			if msg.GetEnd() != nil {
				break
			}
			if chunk := msg.GetChunk(); chunk != nil {
				data = append(data, chunk.GetData()...)
			}
		}
		if err := up.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Result{Result: &runnerv1.TransferResult{
			RequestId: op.GetRequestId(), Ok: true, Etag: "etag",
		}}}); err != nil {
			t.Fatal(err)
		}
		return data
	}
	serveDownload := func(op *runnerv1.FileOperation, data string, total int64) {
		t.Helper()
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
		hdr := &runnerv1.TransferHeader{Size: int64(len(data)), Etag: "abc"}
		if total >= 0 {
			hdr.Total = &total
		}
		if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Header{Header: hdr}}); err != nil {
			t.Fatal(err)
		}
		if data != "" {
			if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Chunk{Chunk: &runnerv1.TransferChunk{Data: []byte(data)}}}); err != nil {
				t.Fatal(err)
			}
		}
		if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_End{End: &runnerv1.TransferEnd{TotalBytes: uint64(len(data))}}}); err != nil {
			t.Fatal(err)
		}
	}

	key := s3TransferSeries{volume.GetString("namespace"), volume.Id, volume.GetString("name")}
	if key.namespaceID != ns.Id {
		t.Fatalf("namespace label %q", key.namespaceID)
	}
	var wantRecv, wantTx uint64
	must := func(addRecv, addTx uint64) {
		t.Helper()
		wantRecv += addRecv
		wantTx += addTx
		recv, tx := p.s3Transfers.snapshot()
		if recv[key] != wantRecv || tx[key] != wantTx {
			t.Fatalf("receive %d want %d, transmit %d want %d", recv[key], wantRecv, tx[key], wantTx)
		}
		if _, ok := recv[s3TransferSeries{other.GetString("namespace"), other.Id, other.GetString("name")}]; ok {
			t.Fatal("other volume was counted")
		}
	}

	if res := call("PUT", "/files/a", "hello", false, nil); res.status != 403 {
		t.Fatalf("anonymous put: %d", res.status)
	}
	if res := call("GET", "/", "", true, nil); res.status != 200 || !bytes.Contains(res.body, []byte("<Name>files</Name>")) {
		t.Fatalf("buckets: %d %s", res.status, res.body)
	}
	must(0, 0)

	done := async("PUT", "/files/a", "hello", true, nil)
	if data := acceptUpload(next(runnerv1.FileOp_FILE_OP_UPLOAD)); string(data) != "hello" {
		t.Fatalf("put bytes %q", data)
	}
	if res := <-done; res.status != 200 {
		t.Fatalf("put: %d %s", res.status, res.body)
	}
	must(5, 0)

	done = async("POST", "/files/multi?uploads", "", true, nil)
	reply(next(runnerv1.FileOp_FILE_OP_MULTIPART_CREATE), &runnerv1.FileResult{HttpStatus: 200, UploadId: "up1"})
	if res := <-done; res.status != 200 || !bytes.Contains(res.body, []byte("up1")) {
		t.Fatalf("create multipart: %d %s", res.status, res.body)
	}
	must(0, 0)
	done = async("PUT", "/files/multi?partNumber=1&uploadId=up1", "ab", true, nil)
	if data := acceptUpload(next(runnerv1.FileOp_FILE_OP_PART)); string(data) != "ab" {
		t.Fatalf("part 1 %q", data)
	}
	if res := <-done; res.status != 200 {
		t.Fatalf("part 1: %d %s", res.status, res.body)
	}
	must(2, 0)
	done = async("PUT", "/files/multi?partNumber=2&uploadId=up1", "cd", true, nil)
	if data := acceptUpload(next(runnerv1.FileOp_FILE_OP_PART)); string(data) != "cd" {
		t.Fatalf("part 2 %q", data)
	}
	if res := <-done; res.status != 200 {
		t.Fatalf("part 2: %d %s", res.status, res.body)
	}
	must(2, 0)
	done = async("POST", "/files/multi?uploadId=up1", `<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"ab"</ETag></Part><Part><PartNumber>2</PartNumber><ETag>"cd"</ETag></Part></CompleteMultipartUpload>`, true, nil)
	reply(next(runnerv1.FileOp_FILE_OP_COMPLETE), &runnerv1.FileResult{HttpStatus: 200, Etag: "abcd-2"})
	if res := <-done; res.status != 200 {
		t.Fatalf("complete: %d %s", res.status, res.body)
	}
	must(0, 0)

	done = async("GET", "/files/a", "", true, nil)
	serveDownload(next(runnerv1.FileOp_FILE_OP_DOWNLOAD), "hello", -1)
	if res := <-done; res.status != 200 || string(res.body) != "hello" {
		t.Fatalf("get: %d %s", res.status, res.body)
	}
	must(0, 5)

	done = async("GET", "/files/a", "", true, func(r *http.Request) { r.Header.Set("Range", "bytes=0-1") })
	op := next(runnerv1.FileOp_FILE_OP_DOWNLOAD)
	if op.GetOffset() != 0 || op.GetLength() != 2 {
		t.Fatalf("range op offset %d length %d", op.GetOffset(), op.GetLength())
	}
	serveDownload(op, "he", 5)
	if res := <-done; res.status != 206 || string(res.body) != "he" {
		t.Fatalf("range: %d %s", res.status, res.body)
	}
	must(0, 2)

	done = async("HEAD", "/files/a", "", true, nil)
	reply(next(runnerv1.FileOp_FILE_OP_STAT), &runnerv1.FileResult{HttpStatus: 200, Content: "file", Size: 5, Etag: "abc"})
	if res := <-done; res.status != 200 {
		t.Fatalf("head: %d", res.status)
	}
	done = async("GET", "/files/?delimiter=/", "", true, nil)
	reply(next(runnerv1.FileOp_FILE_OP_LIST), &runnerv1.FileResult{HttpStatus: 200})
	if res := <-done; res.status != 200 {
		t.Fatalf("list: %d %s", res.status, res.body)
	}
	done = async("DELETE", "/files/a", "", true, nil)
	reply(next(runnerv1.FileOp_FILE_OP_DELETE), &runnerv1.FileResult{HttpStatus: 200})
	if res := <-done; res.status != 204 {
		t.Fatalf("delete: %d", res.status)
	}
	done = async("GET", "/files/missing", "", true, nil)
	op = next(runnerv1.FileOp_FILE_OP_DOWNLOAD)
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
	if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Result{Result: &runnerv1.TransferResult{
		RequestId: op.GetRequestId(), Ok: false, Reason: runnerv1.ErrorReason_ERROR_REASON_NOT_FOUND, Message: "missing",
	}}}); err != nil {
		t.Fatal(err)
	}
	if res := <-done; !bytes.Contains(res.body, []byte("NoSuchKey")) {
		t.Fatalf("missing: %s", res.body)
	}
	if res := call("GET", "/nope/a", "", true, nil); !bytes.Contains(res.body, []byte("NoSuchBucket")) {
		t.Fatalf("missing bucket: %s", res.body)
	}
	must(0, 0)

	done = async("PUT", "/files/dst", "", true, func(r *http.Request) { r.Header.Set("X-Amz-Copy-Source", "/files/a") })
	reply(next(runnerv1.FileOp_FILE_OP_COPY), &runnerv1.FileResult{HttpStatus: 200, Etag: "copy"})
	if res := <-done; !bytes.Contains(res.body, []byte("copy")) {
		t.Fatalf("copy: %s", res.body)
	}
	done = async("PUT", "/files/multi?partNumber=1&uploadId=up1", "", true, func(r *http.Request) {
		r.Header.Set("X-Amz-Copy-Source", "/files/a")
		r.Header.Set("X-Amz-Copy-Source-Range", "bytes=0-1")
	})
	reply(next(runnerv1.FileOp_FILE_OP_PART), &runnerv1.FileResult{HttpStatus: 200, Etag: "pc"})
	if res := <-done; res.status != 200 {
		t.Fatalf("part copy: %d %s", res.status, res.body)
	}
	must(0, 0)

	volume.Set("public", true)
	if err = app.Save(volume); err != nil {
		t.Fatal(err)
	}
	done = async("GET", "/files/pub", "", false, nil)
	serveDownload(next(runnerv1.FileOp_FILE_OP_DOWNLOAD), "pub", -1)
	if res := <-done; res.status != 200 || string(res.body) != "pub" {
		t.Fatalf("public get: %d %s", res.status, res.body)
	}
	must(0, 3)

	framed := "5\r\nhello\r\n0\r\n\r\n"
	if len(framed) == len("hello") {
		t.Fatal("framed fixture is not larger than the object")
	}
	done = async("PUT", "/files/chunked", framed, true, func(r *http.Request) {
		r.Header.Set("X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER")
		r.Header.Set("Content-Encoding", "aws-chunked")
	})
	if data := acceptUpload(next(runnerv1.FileOp_FILE_OP_UPLOAD)); string(data) != "hello" {
		t.Fatalf("chunked bytes %q", data)
	}
	if res := <-done; res.status != 200 {
		t.Fatalf("chunked: %d %s", res.status, res.body)
	}
	must(5, 0)

	gate := make(chan struct{})
	stallDone := make(chan error, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPut, srv.URL+"/files/stall", &stallBody{rest: []byte("hello"), gate: gate})
		if err != nil {
			stallDone <- err
			return
		}
		req.Host = host
		req.ContentLength = -1
		signS3(req, created.Access, created.Secret, time.Now().UTC())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			stallDone <- err
			return
		}
		resp.Body.Close()
		stallDone <- nil
	}()
	stallOp := next(runnerv1.FileOp_FILE_OP_UPLOAD)
	up, err := client.Transfer(runnerCtx(t, auth.GetAccessToken()))
	if err != nil {
		t.Fatal(err)
	}
	if err := up.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
		RequestId: stallOp.GetRequestId(), SessionGeneration: welcome.GetGeneration(),
		Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_UPLOAD, Nonce: stallOp.GetNonce(),
	}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := up.Recv(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		recv, tx := p.s3Transfers.snapshot()
		if recv[key] == wantRecv+5 && tx[key] == wantTx {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stalled upload receive %d want %d", recv[key], wantRecv+5)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(gate)
	select {
	case err := <-stallDone:
		if err == nil {
			t.Fatal("stalled upload succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stalled upload did not finish")
	}
	must(5, 0)

	done = async("PUT", "/files/retry", "hey", true, nil)
	if data := acceptUpload(next(runnerv1.FileOp_FILE_OP_UPLOAD)); string(data) != "hey" {
		t.Fatalf("retry bytes %q", data)
	}
	if res := <-done; res.status != 200 {
		t.Fatalf("retry: %d %s", res.status, res.body)
	}
	must(3, 0)

	volume, err = app.FindRecordById("volumes", volume.Id)
	if err != nil {
		t.Fatal(err)
	}
	w := &shortResponse{limit: 2}
	req, err := http.NewRequest(http.MethodGet, "http://"+host+"/files/wide", nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &core.RequestEvent{App: app}
	e.Response = w
	e.Request = req
	errc := make(chan error, 1)
	go func() {
		errc <- p.s3Download(e, volume, created.Access, api.FileRequest{Op: "download", Path: "wide"}, false)
	}()
	op = next(runnerv1.FileOp_FILE_OP_DOWNLOAD)
	down, err = client.Transfer(runnerCtx(t, auth.GetAccessToken()))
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
	wide := int64(5)
	if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Header{Header: &runnerv1.TransferHeader{Size: wide, Etag: "abc", Total: &wide}}}); err != nil {
		t.Fatal(err)
	}
	if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Chunk{Chunk: &runnerv1.TransferChunk{Data: []byte("hello")}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("short download succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("short download did not stop")
	}
	if w.wrote != 2 {
		t.Fatalf("accepted %d bytes", w.wrote)
	}
	must(0, 2)
}
