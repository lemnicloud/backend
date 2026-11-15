package platform

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"io"
	"net/http"
	"strings"
	"testing"
)

func readyVolume(t *testing.T, app *tests.TestApp, namespace, pool, name string, s3, public bool) *core.Record {
	t.Helper()
	volume := mustCreate(t, app, "volumes", map[string]any{"namespace": namespace, "pool": pool, "name": name, "size_mb": 1024, "s3": s3, "public": public})
	volume, err := app.FindRecordById("volumes", volume.Id)
	if err != nil {
		t.Fatal(err)
	}
	volume.Set("status", "ready")
	volume.Set("s3", s3)
	volume.Set("public", public)
	if err = app.Save(volume); err != nil {
		t.Fatal(err)
	}
	return volume
}

func jsonRequest(t *testing.T, base, method, path, token, body string) fileHTTPResult {
	t.Helper()
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return fileHTTPResult{resp.StatusCode, b, nil}
}
