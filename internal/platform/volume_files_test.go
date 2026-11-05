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
	"github.com/coder/websocket"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/types"
)

type fileHTTPResult struct {
	status int
	body   []byte
	err    error
}

func TestVolumeFileBridge(t *testing.T) {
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
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	volume := mustCreate(t, app, "volumes", map[string]any{"namespace": svc.GetString("namespace"), "pool": tierPool(app, tier), "name": "files", "size_mb": 1024})
	volume, err = app.FindRecordById("volumes", volume.Id)
	if err != nil {
		t.Fatal(err)
	}
	volume.Set("status", "ready")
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
	runnerToken, _ := runner.NewAuthToken()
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
	p.files.mu.Lock()
	p.files.seen[runner.Id] = time.Now()
	p.files.mu.Unlock()
	attach := func(t *testing.T) (*api.FileOffer, *websocket.Conn, *api.FileWire) {
		t.Helper()
		res := request(context.Background(), "GET", "/internal/file-operations", runnerToken, nil)
		if res.status != 200 {
			t.Fatalf("poll: %d %s", res.status, res.body)
		}
		var offer api.FileOffer
		if err := json.Unmarshal(res.body, &offer); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		conn, _, err := websocket.Dial(ctx, wsURL(srv.URL)+"/internal/file-operations/"+offer.ID, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{runnerToken}}})
		if err != nil {
			t.Fatal(err)
		}
		return &offer, conn, &api.FileWire{Conn: websocket.NetConn(ctx, conn, websocket.MessageBinary)}
	}
	t.Run("listing round trip", func(t *testing.T) {
		done := make(chan fileHTTPResult, 1)
		go func() {
			done <- request(context.Background(), "POST", base, token, strings.NewReader(`{"op":"list","path":"folder"}`))
		}()
		offer, conn, wire := attach(t)
		defer conn.CloseNow()
		if offer.Volume != volume.Id || offer.Request.Path != "folder" {
			t.Fatal("bad offer")
		}
		if err := wire.JSON(api.FileResponse{Status: 200, Entries: []api.FileEntry{{Name: "file.txt", Type: "file"}}, Total: 1}); err != nil {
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
		offer, conn, wire := attach(t)
		defer conn.CloseNow()
		if offer.Request.Op != "upload" {
			t.Fatal("not upload")
		}
		total := 0
		for {
			kind, b, e := wire.Read()
			if e != nil {
				t.Fatal(e)
			}
			if kind == api.FileEnd {
				break
			}
			if kind == api.FileData {
				total += len(b)
				if len(b) > api.FileChunk {
					t.Fatal("unbounded frame")
				}
			}
		}
		if total != size {
			t.Fatalf("upload size %d", total)
		}
		if err := wire.JSON(api.FileResponse{Status: 200}); err != nil {
			t.Fatal(err)
		}
		res := <-done
		if res.status != 200 {
			t.Fatalf("upload: %d %s", res.status, res.body)
		}
	})
	t.Run("early upload conflict does not drain the whole body", func(t *testing.T) {
		done := make(chan fileHTTPResult, 1)
		go func() {
			done <- request(context.Background(), "PUT", base+"/upload?path=exists.bin", token, io.LimitReader(zeroFileReader{}, 35<<20))
		}()
		_, conn, wire := attach(t)
		defer conn.CloseNow()
		if e := wire.JSON(api.FileResponse{Status: 409, Error: "Destination already exists."}); e != nil {
			t.Fatal(e)
		}
		res := <-done
		if res.err != nil || res.status != 409 {
			t.Fatalf("early conflict: %+v", res)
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
		_, conn, wire := attach(t)
		defer conn.CloseNow()
		if err := wire.JSON(api.FileResponse{Status: 200, Size: 5}); err != nil {
			t.Fatal(err)
		}
		if err := wire.Send(strings.NewReader("hello")); err != nil {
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
		op := &fileOperation{runner: runner.Id, claimed: true, offer: api.FileOffer{ID: "pending"}}
		p.files.mu.Lock()
		p.files.ops["pending"] = op
		p.files.mu.Unlock()
		other := mustCreate(t, app, "runners", map[string]any{"name": "otherfiles", "pool": runner.GetString("pool"), "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
		otherToken, _ := other.NewAuthToken()
		res := request(context.Background(), "GET", "/internal/file-operations/pending", otherToken, nil)
		if res.status != 404 {
			t.Fatal("wrong runner claimed operation")
		}
		p.files.mu.Lock()
		delete(p.files.ops, "pending")
		p.files.mu.Unlock()
	})
	t.Run("revoked authorization at attachment", func(t *testing.T) {
		op := &fileOperation{runner: runner.Id, user: viewer.Id, claimed: true, offer: api.FileOffer{ID: "revoked-attach", Volume: volume.Id}}
		p.files.mu.Lock()
		p.files.ops[op.offer.ID] = op
		p.files.mu.Unlock()
		result := request(context.Background(), "GET", "/internal/file-operations/"+op.offer.ID, runnerToken, nil)
		if result.status != 404 {
			t.Fatalf("revoked attachment: %d", result.status)
		}
		p.files.mu.Lock()
		delete(p.files.ops, op.offer.ID)
		p.files.mu.Unlock()
	})
	t.Run("assignment checked again at attachment", func(t *testing.T) {
		other, e := app.FindFirstRecordByData("runners", "name", "otherfiles")
		if e != nil {
			t.Fatal(e)
		}
		otherToken, _ := other.NewAuthToken()
		op := &fileOperation{runner: other.Id, user: user.Id, claimed: true, offer: api.FileOffer{ID: "moved-runner", Volume: volume.Id}}
		p.files.mu.Lock()
		p.files.ops[op.offer.ID] = op
		p.files.mu.Unlock()
		result := request(context.Background(), "GET", "/internal/file-operations/"+op.offer.ID, otherToken, nil)
		if result.status != 404 {
			t.Fatalf("moved runner attachment: %d", result.status)
		}
		p.files.mu.Lock()
		delete(p.files.ops, op.offer.ID)
		p.files.mu.Unlock()
	})
	t.Run("cancelled requests release pending operations", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan fileHTTPResult, 1)
		go func() { done <- request(ctx, "POST", base, token, strings.NewReader(`{"op":"list"}`)) }()
		deadline := time.Now().Add(2 * time.Second)
		for {
			p.files.mu.Lock()
			count := len(p.files.ops)
			p.files.mu.Unlock()
			if count > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("operation was not queued")
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
		<-done
		for {
			p.files.mu.Lock()
			count := len(p.files.ops)
			p.files.mu.Unlock()
			if count == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("cancelled operation retained")
			}
			time.Sleep(time.Millisecond)
		}
	})
	t.Run("disconnect closes an attached runner stream", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan fileHTTPResult, 1)
		go func() { done <- request(ctx, "POST", base, token, strings.NewReader(`{"op":"list"}`)) }()
		_, conn, wire := attach(t)
		defer conn.CloseNow()
		cancel()
		<-done
		_ = wire.Conn.SetReadDeadline(time.Now().Add(time.Second))
		if _, _, e := wire.Read(); e == nil {
			t.Fatal("runner stream remained usable after request cancellation")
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
		_, conn, wire := attach(t)
		defer conn.CloseNow()
		time.Sleep(100 * time.Millisecond)
		if e := wire.JSON(api.FileResponse{Status: 200}); e != nil {
			t.Fatal(e)
		}
		res := <-done
		if res.err != nil || res.status != 200 {
			t.Fatalf("absolute deadline cut off operation: %+v", res)
		}
	})
	t.Run("pending and deleting volumes reject file access", func(t *testing.T) {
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
	})

}

type zeroFileReader struct{}

func (zeroFileReader) Read(b []byte) (int, error) { clear(b); return len(b), nil }
