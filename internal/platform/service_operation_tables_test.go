package platform

import (
	"angelcloud/backend/api"
	rv "angelcloud/backend/api/runner/v1"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestServiceOperationTablesContextActivityAndRetries(t *testing.T) {
	app, p := newRPCApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	v, _ := app.FindRecordById("runtime_versions", rel.GetString("runtime_version"))
	v.Set("rpc", "/usr/local/libexec/angelcloud-svc-rpc")
	if err := app.Save(v); err != nil {
		t.Fatal(err)
	}
	cells, _ := app.FindAllRecords("cells")
	setCellState(t, app, cells[0], "starting", "100.96.1.3")
	srv := serveApp(t, app)
	client := dialRunner(t, p)
	auth, err := client.Authenticate(context.Background(), &rv.AuthenticateRequest{Name: "vm1", Secret: "0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := client.Connect(runnerCtx(t, auth.AccessToken))
	if err != nil {
		t.Fatal(err)
	}
	_ = stream.Send(&rv.RunnerToBackend{Body: &rv.RunnerToBackend_Hello{Hello: &rv.Hello{ProtocolVersions: []uint32{1}, Capabilities: []rv.Capability{rv.Capability_CAPABILITY_SERVICE_RPC, rv.Capability_CAPABILITY_SERVICE_RPC_TABLES}}}})
	recvControl(t, ctx, stream, func(m *rv.BackendToRunner) bool { return m.GetWelcome() != nil })
	recvControl(t, ctx, stream, func(m *rv.BackendToRunner) bool { return m.GetSnapshot() != nil })
	d := &api.RPCDescriptor{Protocol: 1, Operations: map[string]*api.RPCOperation{"password.change": {Title: "Change password", TableOnly: true, Fields: map[string]*api.RPCField{"username": {Type: "text", Label: "Username", Required: true}, "password": {Type: "password", Label: "Password", Required: true}}}}, Tables: map[string]*api.RPCTable{"users": {Title: "Users", RowKey: "id", Columns: map[string]*api.RPCTableColumn{"username": {Label: "Username", Type: "text"}}, RowActions: map[string]*api.RPCTableAction{"password.change": {Label: "Change password", Bind: map[string]string{"username": "username"}}}}}}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	var invokes atomic.Int32
	var removed, invalid, wireLeak atomic.Bool
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				return
			}
			req := m.GetServiceRpcRequest()
			if req == nil {
				continue
			}
			res := &rv.ServiceRPCResponse{RequestId: req.RequestId, Done: true, CellGeneration: 1}
			switch req.Method {
			case rv.ServiceRPCMethod_SERVICE_RPC_DESCRIBE:
				res.Descriptor_ = d.Proto()
			case rv.ServiceRPCMethod_SERVICE_RPC_TABLE_READ:
				rows := []*api.RPCTableRow{}
				if !removed.Load() {
					rows = append(rows, &api.RPCTableRow{ID: "123", Revision: "revision-one", Values: map[string]any{"username": "bound_username_canary"}, Actions: map[string]*rv.RPCAvailability{"password.change": {Available: true}}})
				}
				if invalid.Load() && len(rows) > 0 {
					rows[0].Values["password"] = "secret_read_canary"
				}
				res.TableRead = (&api.RPCTableRead{Protocol: 1, Rows: rows}).Proto()
			case rv.ServiceRPCMethod_SERVICE_RPC_INVOKE:
				invokes.Add(1)
				if req.Context == nil || req.Context.RowKey != "123" || req.Values["username"] != nil {
					wireLeak.Store(true)
				}
				res.Event = &rv.RPCEvent{Type: "result", Success: true, Message: "Changed bound_username_canary using password_canary"}
			}
			_ = stream.Send(&rv.RunnerToBackend{Body: &rv.RunnerToBackend_ServiceRpcResponse{ServiceRpcResponse: res}})
		}
	}()
	token := userToken(t, app, "erin")
	_, _ = newUser(t, app, "table-stranger")
	stranger := userToken(t, app, "table-stranger")
	call := func(auth, path, body string, status int) string {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+"/api/services/"+svc.Id+path, strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != status {
			t.Fatalf("%s: %d %s", path, res.StatusCode, raw)
		}
		if status == 200 && res.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("table response cached")
		}
		return string(raw)
	}
	readBody := `{"runtime_version":"` + v.Id + `","descriptor_hash":"` + d.Hash() + `","query":{"limit":50}}`
	call(stranger, "/operation-tables/users/read", readBody, 404)
	call(token, "/operation-tables/users/read", readBody, 200)
	call(token, "/operation-tables/users/read", strings.Replace(readBody, `"limit":50`, `"limit":101`, 1), 400)
	call(token, "/operation-tables/users/read", strings.Replace(readBody, d.Hash(), "old", 1), 409)
	invalid.Store(true)
	if strings.Contains(call(token, "/operation-tables/users/read", readBody, 400), "secret_read_canary") {
		t.Fatal("invalid cell leaked")
	}
	invalid.Store(false)
	events, _ := app.FindAllRecords("activity_events")
	if len(events) != 0 {
		t.Fatal("table reads emitted activity")
	}
	contextJSON := `{"table":"users","action":"password.change","row_key":"123","row_revision":"revision-one"}`
	body := `{"request_key":"table-request","runtime_version":"` + v.Id + `","descriptor_hash":"` + d.Hash() + `","context":` + contextJSON + `,"values":{"password":"password_canary"}}`
	path := "/operations/password.change/invoke"
	call(token, path, strings.Replace(body, `,"context":`+contextJSON, "", 1), 400)
	call(token, path, strings.Replace(body, `"password":"password_canary"`, `"password":"password_canary","username":"postgres"`, 1), 409)
	call(token, path, strings.Replace(body, "revision-one", "stale-revision", 1), 409)
	call(token, path, strings.Replace(body, `"table":"users"`, `"table":"unknown"`, 1), 400)
	raw := call(token, path, body, 202)
	var result map[string]any
	if json.Unmarshal([]byte(raw), &result) != nil {
		t.Fatal(raw)
	}
	id := result["id"].(string)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := app.FindRecordById("service_operation_runs", id)
		if r.GetString("status") == "succeeded" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	r, _ := app.FindRecordById("service_operation_runs", id)
	if r.GetString("status") != "succeeded" {
		t.Fatal("table invoke did not finish")
	}
	if len(r.GetString("context_hash")) != 64 {
		t.Fatal("missing internal context fingerprint")
	}
	data, _ := json.Marshal(r)
	if strings.Contains(string(data), "context_hash") {
		t.Fatal("internal context fingerprint exposed")
	}
	if strings.Contains(string(data), "password_canary") || strings.Contains(string(data), "bound_username_canary") {
		t.Fatal("editable or bound input persisted")
	}
	removed.Store(true)
	call(token, path, body, 202) // Same accepted retry survives target deletion.
	call(token, path, strings.Replace(body, `"row_key":"123"`, `"row_key":"456"`, 1), 409)
	if invokes.Load() != 1 || wireLeak.Load() {
		t.Fatal("invalid table dispatch or retry", invokes.Load(), wireLeak.Load())
	}
	events, _ = app.FindAllRecords("activity_events")
	accepted := 0
	for _, event := range events {
		if event.GetString("result") == "accepted" {
			accepted++
			if event.GetString("action") != "service.operation_requested" {
				t.Fatal("wrong activity action")
			}
			b, _ := json.Marshal(event)
			if strings.Contains(string(b), "password_canary") || strings.Contains(string(b), "bound_username_canary") || strings.Contains(string(b), "context_hash") {
				t.Fatal("table input leaked to activity")
			}
		}
	}
	if accepted != 1 {
		t.Fatal("duplicate acceptance activity", accepted)
	}
	// Old runners receive a fixed upgrade hint before table dispatch.
	if _, err := p.readOperationTable(context.Background(), &rpcTarget{runner: "offline"}, d, "users", api.RPCTableQuery{}); err == nil || !strings.Contains(err.Error(), "Rebuild and restart") {
		t.Fatal("missing capability diagnostic", err)
	}
}
