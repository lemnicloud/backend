package platform

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Opening a shell on a sleeping On-demand service wakes it. The wake must commit while the
// request waits, so the runner can see and start the cell, and the wait must not hold the
// database writer. The shell event commits with the reply.
func TestShellWakesSleepingOnDemandService(t *testing.T) {
	app, _ := newRPCApp(t)
	srv := serveApp(t, app)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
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
	enableOnDemand(t, app, svc)
	if err := retireOnDemand(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	allocated := func() []*core.Record {
		t.Helper()
		rows, err := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "desired_state": "running"})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if len(allocated()) != 0 {
		t.Fatal("the service should be asleep")
	}

	type reply struct {
		status int
		body   string
	}
	done := make(chan reply, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/services/"+svc.Id+"/shell", nil)
		req.Header.Set("Authorization", userToken(t, app, "erin"))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- reply{body: err.Error()}
			return
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		done <- reply{res.StatusCode, string(b)}
	}()

	// The runner only starts a cell it can read: the wake has to be visible outside the request.
	var cell *core.Record
	deadline := time.Now().Add(5 * time.Second)
	for cell == nil {
		if rows := allocated(); len(rows) == 1 {
			cell = rows[0]
		} else if time.Now().After(deadline) {
			t.Fatal("the wake didn't commit while the shell waited for a cell")
		} else {
			time.Sleep(50 * time.Millisecond)
		}
	}
	assertBackendWriterAvailable(t, app)
	if events, _ := app.FindAllRecords("activity_events"); len(events) != 0 {
		t.Fatal("the shell event committed before the shell opened")
	}

	setCellState(t, app, cell, "starting", "100.96.1.3")
	var got reply
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the shell didn't open once the cell started")
	}
	var opened struct{ Ticket string }
	if got.status != http.StatusOK || json.Unmarshal([]byte(got.body), &opened) != nil || opened.Ticket == "" {
		t.Fatalf("open = %d %s", got.status, got.body)
	}
	events, _ := app.FindAllRecords("activity_events")
	if len(events) != 1 || events[0].GetString("action") != "service.shell" || events[0].GetString("result") != "succeeded" {
		t.Fatalf("activity = %d events", len(events))
	}
}
