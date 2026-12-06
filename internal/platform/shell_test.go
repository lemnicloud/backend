package platform

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/coder/websocket"
)

func TestShell(t *testing.T) {
	app, p := newRPCApp(t)
	srv := serveApp(t, app)
	svc, rel, _ := deployFixture(t, app, 2)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	user := userToken(t, app, "erin")
	post := func(token string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/services/"+svc.Id+"/shell", nil)
		req.Header.Set("Authorization", token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, string(b)
	}

	res, body := post(user)
	if res.StatusCode != 400 || !strings.Contains(body, "no shell") {
		t.Fatalf("no shell: %d %s", res.StatusCode, body)
	}
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	rt.Set("shell", "/bin/sh")
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	res, body = post(user)
	if res.StatusCode != 400 || !strings.Contains(body, "Waiting for a starting or running cell") {
		t.Fatalf("stopped service: %d %s", res.StatusCode, body)
	}

	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	if len(cells) != 2 {
		t.Fatalf("cells = %d", len(cells))
	}
	var low *core.Record
	for _, c := range cells {
		setCellState(t, app, c, "starting", "100.96.1.3")
		if low == nil || c.GetInt("slot") < low.GetInt("slot") {
			low = c
		}
	}
	bob, err := newUser(t, app, "bob")
	if err != nil {
		t.Fatal(err)
	}
	res, body = post(userToken(t, app, "bob"))
	if res.StatusCode != 404 {
		t.Fatalf("bob = %d %s", res.StatusCode, body)
	}
	_ = bob

	res, body = post(user)
	if res.StatusCode != 200 || !strings.Contains(body, `"ticket"`) {
		t.Fatalf("open = %d %s", res.StatusCode, body)
	}
	var opened struct {
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal([]byte(body), &opened); err != nil || opened.Ticket == "" {
		t.Fatal(body)
	}
	res, body = post(user)
	if res.StatusCode != 200 {
		t.Fatalf("a ticket nobody connected should be replaced, got %d %s", res.StatusCode, body)
	}
	json.Unmarshal([]byte(body), &opened)

	client := dialRunner(t, p)
	auth, err := client.Authenticate(context.Background(), &runnerv1.AuthenticateRequest{Name: "vm1", Secret: "0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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

	userConn, _, err := websocket.Dial(ctx, wsURL(srv.URL)+"/api/shells/"+opened.Ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer userConn.Close(websocket.StatusNormalClosure, "")
	open := recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetOpenShell() != nil }).GetOpenShell()
	if open.GetCellId() != low.Id || open.GetWorkdir() != "/srv" || open.GetShell() != "/bin/sh" {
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
	if err := sh.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Stdout{Stdout: &runnerv1.ShellStdout{Data: []byte("hi")}}}); err != nil {
		t.Fatal(err)
	}
	typ, data, err := userConn.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || string(data) != "hi" {
		t.Fatalf("user got %v %q %v", typ, data, err)
	}
	if err := userConn.Write(ctx, websocket.MessageText, []byte(`{"cols":80,"rows":24}`)); err != nil {
		t.Fatal(err)
	}
	resize, err := sh.Recv()
	if err != nil || resize.GetResize().GetCols() != 80 || resize.GetResize().GetRows() != 24 {
		t.Fatalf("resize: %v %+v", err, resize)
	}

	res, body = post(user)
	if res.StatusCode != 409 {
		t.Fatalf("second shell = %d %s", res.StatusCode, body)
	}
}

func serveApp(t *testing.T, app core.App) *httptest.Server {
	t.Helper()
	r, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	se := new(core.ServeEvent)
	se.App = app
	se.Router = r
	if err := app.OnServe().Trigger(se); err != nil {
		t.Fatal(err)
	}
	mux, err := se.Router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func wsURL(httpURL string) string {
	return "ws" + strings.TrimPrefix(httpURL, "http")
}

// A saved runtime change doesn't take the shell away until its deploy: the shell comes
// from the runtime of the release the cells run.
func TestShellFollowsReleaseRuntime(t *testing.T) {
	app, _ := newRPCApp(t)
	srv := serveApp(t, app)
	svc, rel, _ := deployFixture(t, app, 2)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	user := userToken(t, app, "erin")
	post := func() (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/services/"+svc.Id+"/shell", nil)
		req.Header.Set("Authorization", user)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res.StatusCode, string(b)
	}

	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	before, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	// The running release keeps the runtime it was built on.
	rel.Set("runtime", before.Id)
	if err := app.Save(rel); err != nil {
		t.Fatal(err)
	}
	withShell := mustCreate(t, app, "runtimes", map[string]any{
		"name": "debian", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{tierPool(app, tier)},
		"enabled": true, "shell": "/bin/sh",
	})
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("runtime", withShell.Id)
	if err := app.Save(svc); err != nil {
		t.Fatalf("service didn't change runtime: %v", err)
	}
	// The release, and so the cells, still run the runtime without a shell.
	if status, body := post(); status != 400 || !strings.Contains(body, "no shell") {
		t.Fatalf("the saved runtime gave the shell: %d %s", status, body)
	}
	rel, _ = app.FindRecordById("releases", rel.Id)
	rel.Set("runtime", withShell.Id)
	if err := app.Save(rel); err != nil {
		t.Fatal(err)
	}
	if status, body := post(); status != 400 || !strings.Contains(body, "Waiting for a starting or running cell") {
		t.Fatalf("the deployed runtime has no shell: %d %s", status, body)
	}
}

func TestServiceInteractiveCellsCurrentReleaseAndState(t *testing.T) {
	app, _ := newRPCApp(t)
	svc, rel, _ := deployFixture(t, app, 2)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	setCellState(t, app, cells[0], "starting", "100.96.1.3")
	setCellState(t, app, cells[1], "running", "100.96.1.4")
	eligible, err := serviceInteractiveCells(app, svc)
	if err != nil || len(eligible) != 2 || eligible[0].Id != cells[1].Id {
		t.Fatalf("prefer running cell: %v %v", eligible, err)
	}
	setCellState(t, app, cells[1], "stopped", "")
	eligible, err = serviceInteractiveCells(app, svc)
	if err != nil || len(eligible) != 1 || eligible[0].Id != cells[0].Id {
		t.Fatalf("starting cell excluded: %v %v", eligible, err)
	}
	svc.Set("release", "superseding-release")
	eligible, err = serviceInteractiveCells(app, svc)
	if err != nil || len(eligible) != 0 {
		t.Fatalf("superseded release selected: %v %v", eligible, err)
	}
}
