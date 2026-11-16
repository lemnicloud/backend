package platform

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	"angelcloud/backend/api"
	"ganigeorgiev.com/pocketbase/dbx"
)

func TestSnapshotAllowsWriterAndRetriesChangedRevision(t *testing.T) {
	app := newApp(t)
	_, _, runner := deployFixture(t, app, 1)
	db := app.ConcurrentDB().(*dbx.DB)
	previous := db.QueryLogFunc
	defer func() { db.QueryLogFunc = previous }()
	entered, release := make(chan struct{}), make(chan struct{})
	var once, unblock sync.Once
	defer unblock.Do(func() { close(release) })
	calls := 0
	db.QueryLogFunc = func(ctx context.Context, duration time.Duration, query string, rows *sql.Rows, err error) {
		if strings.Contains(query, "FROM") && strings.Contains(query, "`cells`") {
			calls++
			once.Do(func() { close(entered); <-release })
		}
	}
	type result struct {
		snapshot *api.WatchResponse
		err      error
	}
	done := make(chan result, 1)
	go func() { out, err := snapshot(app, runner.Id); done <- result{out, err} }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("snapshot did not reach cells")
	}
	assertBackendWriterAvailable(t, app)
	revision, err := CurrentRevision(app)
	if err != nil {
		t.Fatal(err)
	}
	unblock.Do(func() { close(release) })
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.snapshot.Revision != revision || calls < 2 {
			t.Fatalf("mixed snapshot was not retried: rev=%d expected=%d calls=%d", result.snapshot.Revision, revision, calls)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("snapshot did not complete")
	}
}

func TestSnapshotBoundsRevisionRetries(t *testing.T) {
	app := newApp(t)
	_, _, runner := deployFixture(t, app, 1)
	db := app.ConcurrentDB().(*dbx.DB)
	previous := db.QueryLogFunc
	defer func() { db.QueryLogFunc = previous }()
	db.QueryLogFunc = func(ctx context.Context, duration time.Duration, query string, rows *sql.Rows, err error) {
		if strings.Contains(query, "FROM") && strings.Contains(query, "`cells`") {
			assertBackendWriterAvailable(t, app)
		}
	}
	if out, err := snapshot(app, runner.Id); err == nil || out != nil {
		t.Fatal("continuously changing snapshot must be rejected")
	}
}
