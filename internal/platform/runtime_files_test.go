package platform

import (
	"encoding/json"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func TestRuntimeFileOwnerValidationAndHash(t *testing.T) {
	app := newApp(t)
	collection, e := app.FindCollectionByNameOrId("runtimes")
	if e != nil {
		t.Fatal(e)
	}
	record := core.NewRecord(collection)
	record.Set("base_packages", []string{"FreeBSD-runtime"})
	for _, owner := range []string{`1000`, `"1000:1000"`, `"svc:svc"`, `"svc"`, `"root"`, `null`} {
		record.Set("files", json.RawMessage(`[{"path":"/home/svc/file","contents":"hello","mode":"0600","owner":`+owner+`}]`))
		if e := validateRuntime(app, record); e != nil {
			t.Fatalf("owner %s: %v", owner, e)
		}
	}
	record.Set("files", json.RawMessage(`[{"path":"/home/svc/file","owner":"svc"}]`))
	before, e := definitionHash(record)
	if e != nil {
		t.Fatal(e)
	}
	record.Set("files", json.RawMessage(`[{"path":"/home/svc/file","owner":"root"}]`))
	after, e := definitionHash(record)
	if e != nil {
		t.Fatal(e)
	}
	if before == after {
		t.Fatal("owner change did not change template hash")
	}
	record.Set("files", json.RawMessage(`[{"path":"/home/svc/file","owner":"svc; id"}]`))
	if e := validateRuntime(app, record); e == nil || !strings.Contains(e.Error(), "owner") {
		t.Fatalf("invalid owner accepted: %v", e)
	}
}
