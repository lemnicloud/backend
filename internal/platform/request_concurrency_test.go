package platform

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	rv "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func assertBackendWriterAvailable(t *testing.T, app interface{ DB() dbx.Builder }) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := app.DB().NewQuery("UPDATE angel_revision SET value=value+1 WHERE id=1").WithContext(ctx).Execute(); err != nil {
		t.Fatalf("unrelated database writer blocked: %v", err)
	}
}

type gatedRequestBody struct {
	entered, release chan struct{}
	once             sync.Once
	reader           io.Reader
}

func (b *gatedRequestBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return b.reader.Read(p)
}
func (*gatedRequestBody) Close() error { return nil }

func TestActivityReadsRequestBodyWithoutWriter(t *testing.T) {
	app, svc, _ := domainFixture(t)
	srv := serveApp(t, app)
	body := &gatedRequestBody{entered: make(chan struct{}), release: make(chan struct{}), reader: strings.NewReader(`{"entrypoint":"./bin/changed"}`)}
	var release sync.Once
	defer release.Do(func() { close(body.release) })
	req := httptest.NewRequest("PATCH", "/api/collections/services/records/"+svc.Id, body)
	req.Header.Set("Authorization", userToken(t, app, "erin"))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); srv.Config.Handler.ServeHTTP(response, req) }()
	select {
	case <-body.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not read body")
	}
	assertBackendWriterAvailable(t, app)
	release.Do(func() { close(body.release) })
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not finish")
	}
	if response.Code != 200 {
		t.Fatalf("PATCH: %d %s", response.Code, response.Body.String())
	}
	events, _ := app.FindAllRecords("activity_events")
	if len(events) != 1 || events[0].GetString("action") != "service.updated" {
		t.Fatal("body preflight lost activity event")
	}
}

func TestGitPreflightAllowsHeartbeatAndReply(t *testing.T) {
	for _, operation := range []string{"branch", "update", "create"} {
		t.Run(operation, func(t *testing.T) {
			f := newBranchFixture(t)
			f.p.probeRepo = f.p.probeViaRunner
			server := f.p.runnerRPC()
			session := server.broker.replace(f.runner.Id, func() {}, rv.Capability_CAPABILITY_GIT_PROBE)
			defer server.broker.end(session)
			method, path, body, action := "POST", "/api/services/"+f.parent.Id+"/branches", `{"name":"hello-concurrency","ref":"staging"}`, "service.branch_created"
			if operation == "update" {
				method, path, body, action = "PATCH", "/api/collections/services/records/"+f.parent.Id, `{"ref":"staging"}`, "service.updated"
			} else if operation == "create" {
				raw, _ := json.Marshal(map[string]any{"name": "git-created", "namespace": f.parent.GetString("namespace"), "runtime": f.parent.GetString("runtime"), "tier": f.parent.GetString("tier"), "repo_url": "https://git.example.com/hello.git", "ref": "staging", "type": "web", "port": 8080, "entrypoint": "./bin/server"})
				path, body, action = "/api/collections/services/records", string(raw), "service.created"
			}
			done := make(chan fileHTTPResult, 1)
			go func() { done <- jsonRequest(t, f.base, method, path, f.token, body) }()
			var probe *rv.GitProbe
			select {
			case msg := <-session.acks:
				probe = msg.GetGitProbe()
			case result := <-done:
				t.Fatalf("request finished before probe: %d %s", result.status, result.body)
			case <-time.After(3 * time.Second):
				t.Fatal("request did not send probe")
			}
			if probe == nil {
				t.Fatal("unexpected control message")
			}
			assertBackendWriterAvailable(t, f.app)
			controlDone := make(chan error, 1)
			go func() {
				err := server.handleControl(context.Background(), session, f.runner, &rv.RunnerToBackend{Body: &rv.RunnerToBackend_Heartbeat{Heartbeat: &rv.Heartbeat{AppliedRevision: 1}}})
				if err == nil {
					err = server.handleControl(context.Background(), session, f.runner, &rv.RunnerToBackend{Body: &rv.RunnerToBackend_GitProbeResult{GitProbeResult: &rv.GitProbeResult{RequestId: probe.RequestId, Ok: true}}})
				}
				controlDone <- err
			}()
			select {
			case err := <-controlDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("heartbeat blocked the probe reply")
			}
			select {
			case result := <-done:
				if result.status != 200 {
					t.Fatalf("request: %d %s", result.status, result.body)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("request did not receive probe result")
			}
			events, _ := f.app.FindAllRecords("activity_events")
			if len(events) != 1 || events[0].GetString("action") != action {
				t.Fatalf("incorrect activity: %s", activityJSON(events))
			}
		})
	}
}

func TestGitPreflightRejectsConcurrentServiceChanges(t *testing.T) {
	for _, operation := range []string{"branch", "update", "revoked", "port-revoked"} {
		t.Run(operation, func(t *testing.T) {
			f := newBranchFixture(t)
			f.p.probeRepo = f.p.probeViaRunner
			server := f.p.runnerRPC()
			session := server.broker.replace(f.runner.Id, func() {}, rv.Capability_CAPABILITY_GIT_PROBE)
			defer server.broker.end(session)
			method, path, body := "POST", "/api/services/"+f.parent.Id+"/branches", `{"name":"hello-conflict","ref":"staging"}`
			if operation != "branch" {
				method, path, body = "PATCH", "/api/collections/services/records/"+f.parent.Id, `{"ref":"staging"}`
			}
			if operation == "port-revoked" {
				body = `{"ref":"staging","port":8081}`
			}
			done := make(chan fileHTTPResult, 1)
			go func() { done <- jsonRequest(t, f.base, method, path, f.token, body) }()
			var probe *rv.GitProbe
			select {
			case msg := <-session.acks:
				probe = msg.GetGitProbe()
			case <-time.After(3 * time.Second):
				t.Fatal("no probe")
			}
			want := 409
			if operation == "revoked" {
				// Change persisted authority while the preflight is out of transaction.
				_, err := f.app.DB().NewQuery("UPDATE namespaces SET writers='[]',admins='[]' WHERE id={:id}").Bind(dbx.Params{"id": f.parent.GetString("namespace")}).Execute()
				if err != nil {
					t.Fatal(err)
				}
				want = 404
			} else if operation == "port-revoked" {
				_, err := f.app.DB().NewQuery("UPDATE namespaces SET admins='[]' WHERE id={:id}").Bind(dbx.Params{"id": f.parent.GetString("namespace")}).Execute()
				if err != nil {
					t.Fatal(err)
				}
				want = 403
			} else {
				current, _ := f.app.FindRecordById("services", f.parent.Id)
				current.Set("entrypoint", "./bin/concurrent")
				if err := f.app.Save(current); err != nil {
					t.Fatal(err)
				}
			}
			f.p.acceptGitProbeResult(f.runner.Id, &rv.GitProbeResult{RequestId: probe.RequestId, Ok: true})
			select {
			case result := <-done:
				if result.status != want {
					t.Fatalf("request: %d %s", result.status, result.body)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("request did not finish")
			}
			current, _ := f.app.FindRecordById("services", f.parent.Id)
			if current.GetString("ref") == "staging" || current.GetInt("port") == 8081 {
				t.Fatal("stale request overwrote service")
			}
			events, _ := f.app.FindAllRecords("activity_events")
			if len(events) != 1 || events[0].GetString("result") != "failed" {
				t.Fatal("stale/unauthorized request did not record one failure")
			}
		})
	}
}

func TestPreflightMutationsRollBackWithActivityFailure(t *testing.T) {
	for _, operation := range []string{"branch", "update", "create"} {
		t.Run(operation, func(t *testing.T) {
			f := newBranchFixture(t)
			before, _ := f.app.CountRecords("services")
			f.app.OnRecordCreate("activity_events").BindFunc(func(e *core.RecordEvent) error {
				if e.Record.GetString("result") != "failed" {
					return errors.New("activity unavailable")
				}
				return e.Next()
			})
			method, path, body := "POST", "/api/services/"+f.parent.Id+"/branches", `{"name":"hello-rollback","ref":"staging"}`
			if operation == "update" {
				method, path, body = "PATCH", "/api/collections/services/records/"+f.parent.Id, `{"ref":"staging"}`
			} else if operation == "create" {
				raw, _ := json.Marshal(map[string]any{"name": "git-rollback", "namespace": f.parent.GetString("namespace"), "runtime": f.parent.GetString("runtime"), "tier": f.parent.GetString("tier"), "repo_url": "https://git.example.com/hello.git", "ref": "staging", "type": "web", "port": 8080, "entrypoint": "./bin/server"})
				path, body = "/api/collections/services/records", string(raw)
			}
			result := jsonRequest(t, f.base, method, path, f.token, body)
			if result.status != 500 {
				t.Fatalf("request: %d %s", result.status, result.body)
			}
			after, _ := f.app.CountRecords("services")
			current, _ := f.app.FindRecordById("services", f.parent.Id)
			if before != after || current.GetString("ref") != f.parent.GetString("ref") {
				t.Fatal("mutation survived activity failure")
			}
			events, _ := f.app.FindAllRecords("activity_events")
			if len(events) != 1 || events[0].GetString("result") != "failed" {
				t.Fatal("expected exactly one failed event")
			}
		})
	}
}

func TestMalformedRecordBodyRecordsFailureWithoutMutation(t *testing.T) {
	app, svc, _ := domainFixture(t)
	srv := serveApp(t, app)
	result := jsonRequest(t, srv.URL, "PATCH", "/api/collections/services/records/"+svc.Id, userToken(t, app, "erin"), "{")
	if result.status != 400 {
		t.Fatalf("request: %d %s", result.status, result.body)
	}
	events, _ := app.FindAllRecords("activity_events")
	if len(events) != 1 || events[0].GetString("result") != "failed" {
		t.Fatal("known-authority body failure was not recorded")
	}
	current, _ := app.FindRecordById("services", svc.Id)
	if current.GetString("ref") != svc.GetString("ref") {
		t.Fatal("malformed request changed service")
	}
}
