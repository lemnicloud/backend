package platform

import (
	"angelcloud/backend/api"
	rv "angelcloud/backend/api/runner/v1"
	"context"
	"encoding/json"
	"errors"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestServiceOperationsAuthorizationActivityAndDeduplication(t *testing.T) {
	app, p := newRPCApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	v, _ := app.FindRecordById("runtime_versions", rel.GetString("runtime_version"))
	v.Set("rpc", "/usr/local/bin/angelbase-svc-rpc")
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
	_ = stream.Send(&rv.RunnerToBackend{Body: &rv.RunnerToBackend_Hello{Hello: &rv.Hello{ProtocolVersions: []uint32{1}, Capabilities: []rv.Capability{rv.Capability_CAPABILITY_SERVICE_RPC, rv.Capability_CAPABILITY_SERVICE_RPC_SERVICES}}}})
	recvControl(t, ctx, stream, func(m *rv.BackendToRunner) bool { return m.GetWelcome() != nil })
	recvControl(t, ctx, stream, func(m *rv.BackendToRunner) bool { return m.GetSnapshot() != nil })
	d := &api.RPCDescriptor{Protocol: 1, Operations: map[string]*api.RPCOperation{"admin.upsert": {Title: "Save administrator", PostInstall: true, Read: true, Fields: map[string]*api.RPCField{"email": {Type: "email", Label: "Email"}, "password": {Type: "password_random", PasswordCharset: "abcABC123!@", Label: "Password", Required: true}}}}}
	d.Operations["admin.upsert"].Fields["database"] = &api.RPCField{Type: "service", Runtime: "mariadb", Label: "Database"}
	d.Operations["admin.upsert"].Fields["quota"] = &api.RPCField{Type: "integer", Label: "Quota"}
	d.Operations["setup.open"] = &api.RPCOperation{Type: "message", Title: "Finish setup", PostInstall: true, Link: &api.RPCOperationLink{Label: "Open setup", Path: "/setup"}, Fields: map[string]*api.RPCField{}}
	var invokes atomic.Int32
	var quotaOK atomic.Bool
	var leakRead atomic.Bool
	var descriptorFailure atomic.Value
	descriptorFailure.Store("")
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
				if code := descriptorFailure.Load().(string); code != "" {
					res.Descriptor_ = nil
					res.Event = &rv.RPCEvent{Type: "error", Code: code, Message: "descriptor_secret_canary"}
				}
			case rv.ServiceRPCMethod_SERVICE_RPC_INSPECT:
				res.Inspection = &rv.RPCInspection{Protocol: 1, Status: "ready", Operations: map[string]*rv.RPCAvailability{"admin.upsert": {Available: true}}}
			case rv.ServiceRPCMethod_SERVICE_RPC_READ:
				res.Read = &rv.RPCRead{Protocol: 1, Values: api.RPCValuesToProto(map[string]any{"email": "owner@example.com"})}
				if leakRead.Load() {
					res.Read.Values["password"] = api.RPCValueToProto("secret_read_canary")
				}
			case rv.ServiceRPCMethod_SERVICE_RPC_INVOKE:
				invokes.Add(1)
				if n, ok := api.RPCValuesFromProto(req.Values)["quota"].(float64); ok && n == 12 {
					quotaOK.Store(true)
				}
				res.Event = &rv.RPCEvent{Type: "result", Success: true, Message: "saved secret_canary and owner@example.com"}
			}
			_ = stream.Send(&rv.RunnerToBackend{Body: &rv.RunnerToBackend_ServiceRpcResponse{ServiceRpcResponse: res}})
		}
	}()
	token := userToken(t, app, "erin")
	_, _ = newUser(t, app, "operation-stranger")
	stranger := userToken(t, app, "operation-stranger")
	base := "/api/services/" + svc.Id
	call := func(auth, method, path, body string, status int) []byte {
		t.Helper()
		r, _ := http.NewRequest(method, srv.URL+base+path, strings.NewReader(body))
		r.Header.Set("Authorization", auth)
		r.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != status {
			t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, b)
		}
		return b
	}
	call(stranger, "GET", "/operations", "", 404)
	call(stranger, "POST", "/operations/admin.upsert/invoke", `{}`, 404)
	descriptorFailure.Store("invalid_descriptor")
	diagnostic := string(call(token, "GET", "/operations", "", 503))
	if !strings.Contains(diagnostic, `"code":"invalid_descriptor"`) || !strings.Contains(diagnostic, "Rebuild and restart the runner") || strings.Contains(diagnostic, "descriptor_secret_canary") {
		t.Fatalf("unsafe or missing descriptor diagnostic: %s", diagnostic)
	}
	descriptorFailure.Store("untrusted_secret_code")
	diagnostic = string(call(token, "GET", "/operations", "", 503))
	if !strings.Contains(diagnostic, `"code":"rpc_failed"`) || strings.Contains(diagnostic, "untrusted_secret_code") || strings.Contains(diagnostic, "descriptor_secret_canary") {
		t.Fatalf("untrusted diagnostic escaped: %s", diagnostic)
	}
	descriptorFailure.Store("")
	listed := call(token, "GET", "/operations", "", 200)
	var listedBody struct {
		DescriptorHash        string   `json:"descriptor_hash"`
		RuntimeVersion        string   `json:"runtime_version"`
		PostInstallOperations []string `json:"post_install_operations"`
	}
	if err := json.Unmarshal(listed, &listedBody); err != nil {
		t.Fatal(err)
	}
	if listedBody.DescriptorHash != d.Hash() || listedBody.RuntimeVersion != v.Id || !slices.Equal(listedBody.PostInstallOperations, []string{"admin.upsert", "setup.open"}) {
		t.Fatalf("operations list: %s", listed)
	}
	// A viewer reads operations, tables, and runs, but only a developer invokes one.
	viewerUser, _ := newUser(t, app, "operation-viewer")
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	ns.Set("readers", append(ns.GetStringSlice("readers"), viewerUser.Id))
	if err := app.UnsafeWithoutHooks().Save(ns); err != nil {
		t.Fatal(err)
	}
	viewer := userToken(t, app, "operation-viewer")
	call(viewer, "GET", "/operations", "", 200)
	call(viewer, "GET", "/operation-runs", "", 200)
	call(viewer, "POST", "/operations/admin.upsert/invoke", `{}`, 404)
	call(token, "POST", "/operations/setup.open/read", `{}`, 400)
	call(token, "POST", "/operations/inspect", `{}`, 200)
	call(token, "POST", "/operations/admin.upsert/read", `{}`, 200)
	leakRead.Store(true)
	leaked := call(token, "POST", "/operations/admin.upsert/read", `{}`, 400)
	if strings.Contains(string(leaked), "secret_read_canary") {
		t.Fatal("random password leaked through read")
	}
	leakRead.Store(false)
	events, _ := app.FindAllRecords("activity_events")
	if len(events) != 0 {
		t.Fatal("read or unauthorized operation entered activity")
	}
	network := mustCreate(t, app, "networks", map[string]any{"namespace": svc.GetString("namespace"), "name": "default", "ip_range": "10.188.0.0/24"})
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("network", network.Id)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	databaseRuntime := mustCreate(t, app, "runtimes", map[string]any{"name": "mariadb", "application": true, "private": true, "entrypoint": "true", "default_port": 3306, "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{mustPool(t, app, svc)}, "enabled": true})
	mustCreate(t, app, "services", map[string]any{"namespace": svc.GetString("namespace"), "network": network.Id, "name": "database", "repo_url": "https://git.example.com/database.git", "type": "private", "port": 3306, "runtime": databaseRuntime.Id, "entrypoint": "true", "tier": svc.GetString("tier"), "cell_count": 1, "desired_state": "stopped"})
	endpoint := "database." + network.GetString("name") + ".internal:3306"
	body := `{"request_key":"request-one","runtime_version":"` + v.Id + `","descriptor_hash":"` + d.Hash() + `","values":{"email":"owner@example.com","password":"secret_canary","database":"` + endpoint + `","quota":"12"}}`
	invalidEndpoint := strings.Replace(body, endpoint, `https://database.example.com:3306`, 1)
	call(token, "POST", "/operations/admin.upsert/invoke", invalidEndpoint, 400)
	foreignEndpoint := strings.Replace(body, endpoint, "db.example.com:3306", 1)
	call(token, "POST", "/operations/admin.upsert/invoke", foreignEndpoint, 400)
	raw := call(token, "POST", "/operations/admin.upsert/invoke", body, 202)
	var run map[string]any
	_ = json.Unmarshal(raw, &run)
	id := run["id"].(string)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := app.FindRecordById("service_operation_runs", id)
		if r.GetString("status") == "succeeded" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	call(token, "POST", "/operations/admin.upsert/invoke", body, 202)
	if invokes.Load() != 1 {
		t.Fatalf("invocations %d", invokes.Load())
	}
	if !quotaOK.Load() {
		t.Fatal("numeric field arrived as text at the runner")
	}
	events, _ = app.FindAllRecords("activity_events")
	var accepted []*core.Record
	var rejected int
	for _, event := range events {
		if event.GetString("result") == "accepted" {
			accepted = append(accepted, event)
		} else if event.GetString("result") == "failed" {
			rejected++
		}
	}
	if len(accepted) != 1 || rejected != 2 || len(events) != 3 || accepted[0].GetString("action") != "service.operation_requested" {
		t.Fatal("wrong activity", events)
	}
	rawEvents, _ := json.Marshal(events)
	if strings.Contains(string(rawEvents), "database.other.internal") || strings.Contains(string(rawEvents), "secret_canary") {
		t.Fatal("service input leaked into activity")
	}
	events = accepted
	owner, _ := app.FindFirstRecordByData("users", "handle", "erin")
	if events[0].GetString("actor_id") != owner.Id {
		t.Fatal("wrong actor")
	}
	data := call(token, "GET", "/operation-runs/"+id, "", 200)
	if strings.Contains(string(data), "secret_canary") || strings.Contains(string(data), "owner@example.com") {
		t.Fatal("input leaked into execution record")
	}
	call(stranger, "GET", "/operation-runs/"+id, "", 404)
	stale := strings.Replace(strings.Replace(body, "request-one", "request-stale", 1), v.Id, "old-version", 1)
	call(token, "POST", "/operations/admin.upsert/invoke", stale, 409)
	if invokes.Load() != 1 {
		t.Fatal("stale form dispatched an operation")
	}
	call(token, "POST", "/operations/setup.open/invoke", strings.Replace(body, "request-one", "message-request", 1), 400)
	if invokes.Load() != 1 {
		t.Fatal("message dispatched a mutation")
	}
	// An activity failure must roll back acceptance and prevent runner dispatch.
	app.OnRecordCreate("activity_events").BindFunc(func(e *core.RecordEvent) error { return errors.New("activity unavailable") })
	call(token, "POST", "/operations/admin.upsert/invoke", strings.Replace(body, "request-one", "request-two", 1), 500)
	runs, _ := app.FindAllRecords("service_operation_runs")
	if len(runs) != 1 || invokes.Load() != 1 {
		t.Fatal("activity rollback dispatched a mutation")
	}
}
func TestRuntimeRPCValidationHashAndVersionPin(t *testing.T) {
	app, _ := newRPCApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	rt, _ := app.FindRecordById("runtimes", svc.GetString("runtime"))
	before, _ := definitionHash(rt)
	rt.Set("rpc", "/usr/local/bin/angelbase-svc-rpc")
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	after, _ := definitionHash(rt)
	if before == after {
		t.Fatal("RPC path not hashed")
	}
	old, _ := app.FindRecordById("runtime_versions", rel.GetString("runtime_version"))
	if old.GetString("rpc") != "" {
		t.Fatal("old version changed")
	}
	versions, _ := app.FindAllRecords("runtime_versions")
	found := false
	for _, v := range versions {
		if v.GetString("rpc") == rt.GetString("rpc") {
			found = true
		}
	}
	if !found {
		t.Fatal("new runtime version missing RPC snapshot")
	}
	rt.Set("rpc", "/bin/sh -c evil")
	if app.Save(rt) == nil {
		t.Fatal("accepted command instead of executable path")
	}
}

func TestServiceRPCFinalSurvivesProgressBackpressure(t *testing.T) {
	p := &Platform{}
	ch := make(chan *rv.ServiceRPCResponse, 1)
	ch <- &rv.ServiceRPCResponse{Event: &rv.RPCEvent{Type: "progress"}}
	p.rpcHub.waiting = map[string]serviceRPCWait{"request": {runner: "runner", results: ch}}
	p.acceptServiceRPC("foreign", &rv.ServiceRPCResponse{RequestId: "request", Done: true})
	if (<-ch).Done {
		t.Fatal("foreign runner answered")
	}
	ch <- &rv.ServiceRPCResponse{Event: &rv.RPCEvent{Type: "progress"}}
	p.acceptServiceRPC("runner", &rv.ServiceRPCResponse{RequestId: "request", Done: true, Event: &rv.RPCEvent{Type: "result", Success: true}})
	if !(<-ch).Done {
		t.Fatal("final result lost under backpressure")
	}
}
