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

	"github.com/coder/websocket"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
)

func TestShell(t *testing.T) {
	app := newApp(t)
	srv := serveApp(t, app)
	svc, rel, runner := deployFixture(t, app, 2)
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
	if res.StatusCode != 400 || !strings.Contains(body, "isn't running") {
		t.Fatalf("stopped service: %d %s", res.StatusCode, body)
	}

	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	if len(cells) != 2 {
		t.Fatalf("cells = %d", len(cells))
	}
	var low *core.Record
	for _, c := range cells {
		setCellState(t, app, c, "running", "100.96.1.3")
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

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	userConn, _, err := websocket.Dial(ctx, wsURL(srv.URL)+"/api/shells/"+opened.Ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer userConn.Close(websocket.StatusNormalClosure, "")

	pollReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/internal/shells", nil)
	token, err := runner.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	pollReq.Header.Set("Authorization", token)
	pollRes, err := http.DefaultClient.Do(pollReq)
	if err != nil {
		t.Fatal(err)
	}
	pollBody, _ := io.ReadAll(pollRes.Body)
	pollRes.Body.Close()
	if pollRes.StatusCode != 200 || !strings.Contains(string(pollBody), low.Id) {
		t.Fatalf("poll = %d %s", pollRes.StatusCode, pollBody)
	}
	var offer struct {
		ID, Cell, Workdir, Shell string
	}
	if err := json.Unmarshal(pollBody, &offer); err != nil || offer.Cell != low.Id || offer.Workdir != "/srv" || offer.Shell != "/bin/sh" {
		t.Fatalf("offer = %s", pollBody)
	}

	runConn, _, err := websocket.Dial(ctx, wsURL(srv.URL)+"/internal/shells/"+offer.ID, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runConn.Close(websocket.StatusNormalClosure, "")
	if err := runConn.Write(ctx, websocket.MessageBinary, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	typ, data, err := userConn.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || string(data) != "hi" {
		t.Fatalf("user got %v %q %v", typ, data, err)
	}
	if err := userConn.Write(ctx, websocket.MessageText, []byte(`{"cols":80,"rows":24}`)); err != nil {
		t.Fatal(err)
	}
	typ, data, err = runConn.Read(ctx)
	if err != nil || typ != websocket.MessageText || string(data) != `{"cols":80,"rows":24}` {
		t.Fatalf("runner got %v %q %v", typ, data, err)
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
