package platform

import (
	"errors"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

// Hold a database operation in flight to exercise shutdown independently of
// query timing. Return an error after release so a broken shutdown cannot panic.
type blockedEdgeApp struct {
	core.App
	entered chan struct{}
	release chan struct{}
}

func (a *blockedEdgeApp) FindAllRecords(collection any, exprs ...dbx.Expression) ([]*core.Record, error) {
	if collection == "edges" {
		select {
		case <-a.entered:
		default:
			close(a.entered)
		}
		<-a.release
		return nil, errors.New("test query released")
	}
	return a.App.FindAllRecords(collection, exprs...)
}

func TestShutdownWaitsForEdgeReconciler(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	blocked := &blockedEdgeApp{App: app, entered: make(chan struct{}), release: make(chan struct{})}
	Register(blocked)
	serveApp(t, blocked)
	select {
	case <-blocked.entered:
	case <-time.After(5 * time.Second):
		close(blocked.release)
		t.Fatal("reconciler did not start")
	}

	finished := make(chan error, 1)
	go func() {
		finished <- app.OnTerminate().Trigger(&core.TerminateEvent{App: app})
	}()
	select {
	case err := <-finished:
		close(blocked.release)
		t.Fatalf("termination returned before the reconciler finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(blocked.release)
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("termination did not finish after the reconciler was released")
	}
}
