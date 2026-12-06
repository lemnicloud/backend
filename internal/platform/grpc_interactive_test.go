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
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/coder/websocket"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestWriteSnapshotParts(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), snapshotInlineMax)
	snap := &runnerv1.Snapshot{
		Revision: 7,
		Runner:   &runnerv1.RunnerIdentity{Id: "runner"},
		Config:   map[string][]byte{"blob": payload},
	}
	var raw []byte
	var count uint32
	if err := writeSnapshot(func(msg *runnerv1.BackendToRunner) error {
		part := msg.GetSnapshotPart()
		if part == nil || msg.GetSnapshot() != nil {
			t.Fatal("large snapshot was sent inline")
		}
		if count == 0 {
			count = part.GetCount()
		}
		if part.GetIndex() != uint32(len(raw)/snapshotPartSize) {
			t.Fatalf("part index %d", part.GetIndex())
		}
		raw = append(raw, part.GetPayload()...)
		return nil
	}, snap); err != nil {
		t.Fatal(err)
	}
	if count < 2 {
		t.Fatalf("parts = %d", count)
	}
	got := &runnerv1.Snapshot{}
	if err := proto.Unmarshal(raw, got); err != nil {
		t.Fatal(err)
	}
	if got.GetRevision() != 7 || !bytes.Equal(got.GetConfig()["blob"], payload) {
		t.Fatal("snapshot did not round trip")
	}
}

func TestRunnerGRPCFilesAndShell(t *testing.T) {
	app, p := newRPCApp(t)
	svc, rel, runner := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	rt.Set("shell", "/bin/sh")
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	cells, err := app.FindAllRecords("cells")
	if err != nil || len(cells) == 0 {
		t.Fatal(err, len(cells))
	}
	setCellState(t, app, cells[0], "running", "100.96.1.3")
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
	srv := serveApp(t, app)
	client := dialRunner(t, p)
	auth, err := client.Authenticate(context.Background(), &runnerv1.AuthenticateRequest{Name: "vm1", Secret: "0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream, err := client.Connect(runnerCtx(t, auth.GetAccessToken()))
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Hello{Hello: &runnerv1.Hello{ProtocolVersions: []uint32{1}}}}); err != nil {
		t.Fatal(err)
	}
	welcome := recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetWelcome() != nil }).GetWelcome()
	if !hasCap(welcome.GetCapabilities(), runnerv1.Capability_CAPABILITY_FILES) || !hasCap(welcome.GetCapabilities(), runnerv1.Capability_CAPABILITY_SHELL) {
		t.Fatalf("capabilities = %v", welcome.GetCapabilities())
	}
	_ = recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetSnapshot() != nil })
	if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Heartbeat{Heartbeat: &runnerv1.Heartbeat{AppliedRevision: 1}}}); err != nil {
		t.Fatal(err)
	}
	token := userToken(t, app, "erin")
	base := "/api/volumes/" + volume.Id + "/files"
	call := func(method, url, auth string, body io.Reader) fileHTTPResult {
		rctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		req, _ := http.NewRequestWithContext(rctx, method, srv.URL+url, body)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return fileHTTPResult{err: err}
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		return fileHTTPResult{res.StatusCode, b, err}
	}

	t.Run("list", func(t *testing.T) {
		done := make(chan fileHTTPResult, 1)
		go func() {
			done <- call(http.MethodPost, base, token, strings.NewReader(`{"op":"list","path":"folder"}`))
		}()
		op := recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetFileOperation() != nil }).GetFileOperation()
		if op.GetOp() != runnerv1.FileOp_FILE_OP_LIST || op.GetPath() != "folder" || op.GetVolumeId() != volume.Id {
			t.Fatalf("op = %+v", op)
		}
		if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_FileResult{FileResult: &runnerv1.FileResult{
			RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(), Completed: true, HttpStatus: 200,
			Entries: []*runnerv1.FileEntryResult{{Name: "notes", Type: "file", Size: 4, ModifiedUnixMs: time.Now().UnixMilli()}},
		}}}); err != nil {
			t.Fatal(err)
		}
		res := <-done
		if res.err != nil || res.status != 200 || !bytes.Contains(res.body, []byte("notes")) {
			t.Fatalf("list: %+v", res)
		}
	})

	t.Run("chunked upload", func(t *testing.T) {
		reply := func(op *runnerv1.FileOperation, result *runnerv1.FileResult) {
			t.Helper()
			result.RequestId, result.SessionGeneration, result.Completed = op.GetRequestId(), welcome.GetGeneration(), true
			if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_FileResult{FileResult: result}}); err != nil {
				t.Fatal(err)
			}
		}
		nextOp := func(want runnerv1.FileOp) *runnerv1.FileOperation {
			t.Helper()
			return recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetFileOperation().GetOp() == want }).GetFileOperation()
		}

		// A file already there, without replace: 409 before anything is created.
		done := make(chan fileHTTPResult, 1)
		go func() { done <- call(http.MethodPost, base+"/uploads", token, strings.NewReader(`{"path":"big.zip"}`)) }()
		reply(nextOp(runnerv1.FileOp_FILE_OP_STAT), &runnerv1.FileResult{HttpStatus: 200, Content: "file", Size: 9})
		if res := <-done; res.status != 409 {
			t.Fatalf("existing file: %+v", res)
		}

		// Start: a stat that finds nothing, then the upload is created.
		go func() { done <- call(http.MethodPost, base+"/uploads", token, strings.NewReader(`{"path":"big.zip"}`)) }()
		reply(nextOp(runnerv1.FileOp_FILE_OP_STAT), &runnerv1.FileResult{HttpStatus: 404, Error: "missing"})
		create := nextOp(runnerv1.FileOp_FILE_OP_MULTIPART_CREATE)
		if create.GetPath() != "big.zip" {
			t.Fatalf("create %+v", create)
		}
		reply(create, &runnerv1.FileResult{HttpStatus: 200, UploadId: "up1"})
		if res := <-done; res.status != 200 || !bytes.Contains(res.body, []byte(`"upload_id":"up1"`)) {
			t.Fatalf("start: %+v %s", res, res.body)
		}

		// A part streams over Transfer like an upload.
		go func() {
			done <- call(http.MethodPut, base+"/uploads/up1/parts/1?path=big.zip", token, strings.NewReader("part-one"))
		}()
		part := nextOp(runnerv1.FileOp_FILE_OP_PART)
		if part.GetUploadId() != "up1" || part.GetPartNumber() != 1 || part.GetDestination() != "" {
			t.Fatalf("part %+v", part)
		}
		up, err := client.Transfer(runnerCtx(t, auth.GetAccessToken()))
		if err != nil {
			t.Fatal(err)
		}
		if err := up.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
			RequestId: part.GetRequestId(), SessionGeneration: welcome.GetGeneration(),
			Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_UPLOAD, Nonce: part.GetNonce(),
		}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := up.Recv(); err != nil {
			t.Fatal(err)
		}
		var got []byte
		for {
			msg, err := up.Recv()
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, msg.GetChunk().GetData()...)
			if msg.GetEnd() != nil {
				break
			}
		}
		if string(got) != "part-one" {
			t.Fatalf("part bytes %q", got)
		}
		if err := up.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Result{Result: &runnerv1.TransferResult{RequestId: part.GetRequestId(), Ok: true, Etag: "e1", Size: 8}}}); err != nil {
			t.Fatal(err)
		}
		if res := <-done; res.status != 200 || !bytes.Contains(res.body, []byte(`"etag":"e1"`)) {
			t.Fatalf("part: %+v %s", res, res.body)
		}
		if res := call(http.MethodPut, base+"/uploads/up1/parts/0?path=big.zip", token, strings.NewReader("x")); res.status != 400 {
			t.Fatalf("part 0: %+v", res)
		}

		// Complete passes the parts and replace through.
		go func() {
			done <- call(http.MethodPost, base+"/uploads/up1/complete", token, strings.NewReader(`{"path":"big.zip","replace":true,"parts":[{"number":1,"etag":"e1"}]}`))
		}()
		complete := nextOp(runnerv1.FileOp_FILE_OP_COMPLETE)
		if complete.GetUploadId() != "up1" || !complete.GetReplace() || len(complete.GetParts()) != 1 || complete.GetParts()[0].GetEtag() != "e1" {
			t.Fatalf("complete %+v", complete)
		}
		reply(complete, &runnerv1.FileResult{HttpStatus: 200, Etag: "e1-1"})
		if res := <-done; res.status != 200 {
			t.Fatalf("complete: %+v", res)
		}

		// Abort.
		go func() { done <- call(http.MethodDelete, base+"/uploads/up1?path=big.zip", token, nil) }()
		reply(nextOp(runnerv1.FileOp_FILE_OP_ABORT), &runnerv1.FileResult{HttpStatus: 200})
		if res := <-done; res.status != 200 {
			t.Fatalf("abort: %+v", res)
		}
	})

	t.Run("upload and download", func(t *testing.T) {
		done := make(chan fileHTTPResult, 1)
		go func() {
			done <- call(http.MethodPut, base+"/upload?path=note.txt", token, strings.NewReader("hello"))
		}()
		op := recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool {
			return msg.GetFileOperation().GetOp() == runnerv1.FileOp_FILE_OP_UPLOAD
		}).GetFileOperation()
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
		var got []byte
		for {
			msg, err := up.Recv()
			if err != nil {
				t.Fatal(err)
			}
			if chunk := msg.GetChunk(); chunk != nil {
				if len(chunk.GetData()) > api.FileChunk {
					t.Fatal("chunk too large")
				}
				got = append(got, chunk.GetData()...)
			}
			if msg.GetEnd() != nil {
				break
			}
		}
		if string(got) != "hello" {
			t.Fatalf("upload bytes %q", got)
		}
		if err := up.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Result{Result: &runnerv1.TransferResult{RequestId: op.GetRequestId(), Ok: true}}}); err != nil {
			t.Fatal(err)
		}
		res := <-done
		if res.err != nil || res.status != 200 {
			t.Fatalf("upload: %+v", res)
		}

		ticketRes := call(http.MethodPost, base+"/download", token, strings.NewReader(`{"path":"file.txt"}`))
		var ticket struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(ticketRes.body, &ticket); err != nil || ticket.URL == "" {
			t.Fatalf("ticket: %+v", ticketRes)
		}
		go func() { done <- call(http.MethodGet, ticket.URL, "", nil) }()
		op = recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool {
			return msg.GetFileOperation().GetOp() == runnerv1.FileOp_FILE_OP_DOWNLOAD
		}).GetFileOperation()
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
		if res.err != nil || res.status != 200 || string(res.body) != "hello" {
			t.Fatalf("download: %+v", res)
		}
	})

	t.Run("shell", func(t *testing.T) {
		stale, err := client.Shell(runnerCtx(t, auth.GetAccessToken()))
		if err != nil {
			t.Fatal(err)
		}
		if err := stale.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Attach{Attach: &runnerv1.ShellAttach{
			RequestId: "missing", SessionGeneration: welcome.GetGeneration() + 9, Nonce: "nope",
		}}}); err != nil {
			t.Fatal(err)
		}
		_, err = stale.Recv()
		if status.Code(err) != codes.Aborted {
			t.Fatalf("stale shell: %v", err)
		}

		res := call(http.MethodPost, "/api/services/"+svc.Id+"/shell", token, nil)
		var opened struct {
			Ticket string `json:"ticket"`
		}
		if err := json.Unmarshal(res.body, &opened); err != nil || opened.Ticket == "" {
			t.Fatalf("open: %+v", res)
		}
		user, _, err := websocket.Dial(ctx, wsURL(srv.URL)+"/api/shells/"+opened.Ticket, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer user.Close(websocket.StatusNormalClosure, "")
		open := recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetOpenShell() != nil }).GetOpenShell()
		if open.GetCellId() != cells[0].Id || open.GetShell() != "/bin/sh" || open.GetNonce() == "" {
			t.Fatalf("open shell = %+v", open)
		}
		sh, err := client.Shell(runnerCtx(t, auth.GetAccessToken()))
		if err != nil {
			t.Fatal(err)
		}
		if err := sh.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Attach{Attach: &runnerv1.ShellAttach{
			RequestId: open.GetRequestId(), SessionGeneration: welcome.GetGeneration(), Nonce: open.GetNonce(),
		}}}); err != nil {
			t.Fatal(err)
		}
		if attached, err := sh.Recv(); err != nil || attached.GetAttached() == nil {
			t.Fatalf("attached: %v %+v", err, attached)
		}
		if err := user.Write(ctx, websocket.MessageText, []byte(`{"cols":0,"rows":1}`)); err != nil {
			t.Fatal(err)
		}
		if err := user.Write(ctx, websocket.MessageText, []byte(`{"cols":80,"rows":24}`)); err != nil {
			t.Fatal(err)
		}
		resize, err := sh.Recv()
		if err != nil || resize.GetResize().GetCols() != 80 || resize.GetResize().GetRows() != 24 {
			t.Fatalf("resize: %v %+v", err, resize)
		}
		if err := sh.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Stdout{Stdout: &runnerv1.ShellStdout{Data: []byte("hi")}}}); err != nil {
			t.Fatal(err)
		}
		typ, data, err := user.Read(ctx)
		if err != nil || typ != websocket.MessageBinary || string(data) != "hi" {
			t.Fatalf("stdout %v %q %v", typ, data, err)
		}
		if err := sh.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Exit{Exit: &runnerv1.ShellExit{}}}); err != nil {
			t.Fatal(err)
		}
		_, _ = sh.Recv()

		res = call(http.MethodPost, "/api/services/"+svc.Id+"/shell", token, nil)
		if err := json.Unmarshal(res.body, &opened); err != nil || res.status != 200 {
			t.Fatalf("second open: %+v", res)
		}
		user2, _, err := websocket.Dial(ctx, wsURL(srv.URL)+"/api/shells/"+opened.Ticket, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer user2.Close(websocket.StatusNormalClosure, "")
		open = recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetOpenShell() != nil }).GetOpenShell()
		sh, err = client.Shell(runnerCtx(t, auth.GetAccessToken()))
		if err != nil {
			t.Fatal(err)
		}
		if err := sh.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Attach{Attach: &runnerv1.ShellAttach{
			RequestId: open.GetRequestId(), SessionGeneration: welcome.GetGeneration(), Nonce: open.GetNonce(),
		}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := sh.Recv(); err != nil {
			t.Fatal(err)
		}
		if err := sh.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_StartError{StartError: &runnerv1.ShellStartError{Message: "The shell didn't start."}}}); err != nil {
			t.Fatal(err)
		}
		_, data, err = user2.Read(ctx)
		if err != nil || !bytes.Contains(data, []byte("The shell didn't start.")) {
			t.Fatalf("start error %q %v", data, err)
		}
	})
	// A command runs without a terminal: the runner gets it with its stdin, and the caller
	// gets stdout, stderr and the exit code, even while a console shell is open.
	t.Run("exec", func(t *testing.T) {
		done := make(chan fileHTTPResult, 1)
		go func() {
			done <- call(http.MethodPost, "/api/services/"+svc.Id+"/exec", token, strings.NewReader(`{"command":"wc -c","stdin":"hello","timeout":10}`))
		}()
		open := recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetOpenShell() != nil }).GetOpenShell()
		if open.GetCommand() != "wc -c" || open.GetShell() != "/bin/sh" {
			t.Fatalf("open exec = %+v", open)
		}
		sh, err := client.Shell(runnerCtx(t, auth.GetAccessToken()))
		if err != nil {
			t.Fatal(err)
		}
		if err := sh.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Attach{Attach: &runnerv1.ShellAttach{
			RequestId: open.GetRequestId(), SessionGeneration: welcome.GetGeneration(), Nonce: open.GetNonce(),
		}}}); err != nil {
			t.Fatal(err)
		}
		if attached, err := sh.Recv(); err != nil || attached.GetAttached() == nil {
			t.Fatalf("attached: %v %+v", err, attached)
		}
		in, err := sh.Recv()
		if err != nil || string(in.GetStdin().GetData()) != "hello" || !in.GetStdin().GetEof() {
			t.Fatalf("stdin: %v %+v", err, in)
		}
		for _, msg := range []*runnerv1.ShellRunner{
			{Body: &runnerv1.ShellRunner_Stdout{Stdout: &runnerv1.ShellStdout{Data: []byte("5\n")}}},
			{Body: &runnerv1.ShellRunner_Stderr{Stderr: &runnerv1.ShellStderr{Data: []byte("warning\n")}}},
			{Body: &runnerv1.ShellRunner_Exit{Exit: &runnerv1.ShellExit{Code: 2}}},
		} {
			if err := sh.Send(msg); err != nil {
				t.Fatal(err)
			}
		}
		res := <-done
		var got struct {
			ExitCode *int   `json:"exit_code"`
			Stdout   string `json:"stdout"`
			Stderr   string `json:"stderr"`
			TimedOut bool   `json:"timed_out"`
		}
		if err := json.Unmarshal(res.body, &got); err != nil || res.status != 200 || got.ExitCode == nil || *got.ExitCode != 2 || got.Stdout != "5\n" || got.Stderr != "warning\n" || got.TimedOut {
			t.Fatalf("exec: %+v %s", res, res.body)
		}
		if res := call(http.MethodPost, "/api/services/"+svc.Id+"/exec", token, strings.NewReader(`{"command":""}`)); res.status != 400 {
			t.Fatalf("empty command: %+v", res)
		}
	})
}

func recvControl(t *testing.T, ctx context.Context, stream runnerv1.Runner_ConnectClient, match func(*runnerv1.BackendToRunner) bool) *runnerv1.BackendToRunner {
	t.Helper()
	for {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if match(msg) {
			return msg
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		default:
		}
	}
}

func hasCap(list []runnerv1.Capability, want runnerv1.Capability) bool {
	for _, c := range list {
		if c == want {
			return true
		}
	}
	return false
}
