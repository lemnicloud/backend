package platform

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"angelcloud/backend/api"
	edgev1 "angelcloud/backend/api/edge/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/coder/websocket"
	"google.golang.org/grpc"
)

// Exercise the real proxy and authenticated control stream. Only the runner is simulated.
func TestOnDemandEdgeColdStart(t *testing.T) {
	binary := os.Getenv("KPROXY_TEST_BINARY")
	if binary == "" {
		t.Skip("set KPROXY_TEST_BINARY to the built proxy")
	}
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			_, _, _ = c.Read(r.Context())
			return
		}
		_, _ = io.WriteString(w, r.URL.RequestURI())
	}))
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "http://"))
	rel, err := app.FindRecordById("releases", rel.Id)
	if err != nil {
		t.Fatal(err)
	}
	rel.Set("port", port)
	if err := app.Save(rel); err != nil {
		t.Fatal(err)
	}
	enableOnDemand(t, app, svc)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	// Sleep it so the edge, not the deployment, has to wake it.
	if err := retireOnDemand(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	setConfig(t, app, "services.domain", "apps.example.com")
	setConfig(t, app, onDemandIdleTimeoutKey, 1)
	setConfig(t, app, onDemandWakeTimeoutKey, 3)
	edge := kproxyEdge(t, app)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	host := serviceHost(svc.GetString("name"), ns.GetString("slug"), "apps.example.com")
	grpcAddr, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	edgev1.RegisterEdgeServer(server, &edgeServer{p: &Platform{app: app, shells: newShellHub()}})
	go server.Serve(grpcAddr)
	defer server.Stop()
	addr, admin := freeAddress(t), freeAddress(t)
	cmd := exec.Command(binary, "--backend", "http://"+grpcAddr.Addr().String(), "--edge-id", edge.Id, "--http", addr, "--https", freeAddress(t), "--quic", freeAddress(t), "--bridge", freeAddress(t), "--admin", admin)
	cmd.Env = append(os.Environ(), "KPROXY_TOKEN="+strings.Repeat("test-token-", 4))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); _ = cmd.Wait() }()
	wait := func(label string, ready func() bool) {
		t.Helper()
		until := time.Now().Add(10 * time.Second)
		for !ready() {
			if time.Now().After(until) {
				t.Fatal(label)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	wait("proxy did not apply snapshot", func() bool {
		r, err := http.Get("http://" + admin)
		if err != nil {
			return false
		}
		r.Body.Close()
		return r.StatusCode == 200
	})
	cells := func() []*core.Record {
		t.Helper()
		c, err := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "desired_state": "running"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if len(cells()) != 0 {
		t.Fatal("the service did not sleep before the edge test")
	}
	client := &http.Client{Timeout: 6 * time.Second}
	responses := make(chan error, 4)
	for range 4 {
		go func() {
			req, _ := http.NewRequest("GET", "http://"+addr+"/held?x=1", nil)
			req.Host = host
			r, err := client.Do(req)
			if err == nil {
				body, _ := io.ReadAll(r.Body)
				r.Body.Close()
				if r.StatusCode != 200 || string(body) != "/held?x=1" {
					err = fmt.Errorf("status %d, body %.120s", r.StatusCode, body)
				}
			}
			responses <- err
		}()
	}
	wait("edge did not wake the service", func() bool { return len(cells()) > 0 })
	allocated := cells()
	if len(allocated) != 1 {
		t.Fatal("concurrent wake allocated", len(allocated))
	}
	cell := allocated[0]
	if err := applyCellStatus(context.Background(), app, cell, api.CellStatus{ActualState: "running", Ready: true, IP: "127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if err := <-responses; err != nil {
			t.Fatal(err)
		}
	}
	wsClient := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}}}
	ws, _, err := websocket.Dial(context.Background(), "ws://"+host+"/ws", &websocket.DialOptions{HTTPClient: wsClient})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	// Remove the backend's short readiness grace so the connection is what prevents sleep.
	setCellState(t, app, cell, "running", "127.0.0.1")
	time.Sleep(2500 * time.Millisecond)
	if len(cells()) != 1 {
		t.Fatal("active WebSocket was retired")
	}
	ws.CloseNow()
	wait("service did not sleep after WebSocket closed", func() bool { return len(cells()) == 0 })
	req, _ := http.NewRequest("GET", "http://"+addr+"/timeout", nil)
	req.Host = host
	r, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != 503 || r.Header.Get("Retry-After") == "" {
		t.Fatalf("wake timeout status %d retry %q", r.StatusCode, r.Header.Get("Retry-After"))
	}
	if c := cells(); len(c) != 1 || c[0].Id == cell.Id {
		t.Fatal("edge did not wake a fresh cell after retirement")
	}
}
