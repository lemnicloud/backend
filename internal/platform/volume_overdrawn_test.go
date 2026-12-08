package platform

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func TestFileManagerOverdrawn(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	Register(app)
	svc, _, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err = app.Save(runner); err != nil {
		t.Fatal(err)
	}
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	volume := mustCreate(t, app, "volumes", map[string]any{
		"namespace": svc.GetString("namespace"), "pool": tierPool(app, tier), "name": "files", "size_mb": 1024,
	})
	volume, err = app.FindRecordById("volumes", volume.Id)
	if err != nil {
		t.Fatal(err)
	}
	volume.Set("status", "ready")
	volume.Set("s3", true)
	if err = app.Save(volume); err != nil {
		t.Fatal(err)
	}
	ns, err := app.FindRecordById("namespaces", volume.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	ns.Set("credits", -1)
	if err = app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if _, err = newUser(t, app, "strangerdebt"); err != nil {
		t.Fatal(err)
	}
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	request := func(method, url, auth, body string) fileHTTPResult {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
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
	base := "/api/volumes/" + volume.Id + "/files"
	denied := func(name string, res fileHTTPResult) {
		t.Helper()
		if res.status != http.StatusForbidden || !bytes.Contains(res.body, []byte(namespaceOverdrawnMessage)) {
			t.Fatalf("%s: want out of credits, got %d %s", name, res.status, res.body)
		}
	}
	// Listing and deleting still work, so an overdrawn namespace can bring its storage down. No
	// runner is connected, so they get as far as the runner.
	for _, op := range []string{`{"op":"list"}`, `{"op":"delete","path":"note.txt"}`} {
		if res := request(http.MethodPost, base, token, op); bytes.Contains(res.body, []byte(namespaceOverdrawnMessage)) {
			t.Fatalf("%s: want allowed, got %d %s", op, res.status, res.body)
		}
	}
	if res := request(http.MethodDelete, base+"/uploads/up?path=big.bin", token, ""); bytes.Contains(res.body, []byte(namespaceOverdrawnMessage)) {
		t.Fatalf("abort: want allowed, got %d %s", res.status, res.body)
	}
	for _, op := range []string{
		`{"op":"read","path":"note.txt"}`,
		`{"op":"write","path":"note.txt","content":"hi"}`,
		`{"op":"mkdir","path":"dir"}`,
		`{"op":"copy","path":"note.txt","destination":"copy.txt"}`,
	} {
		denied(op, request(http.MethodPost, base, token, op))
	}
	denied("upload", request(http.MethodPut, base+"/upload?path=a.txt", token, ""))
	denied("chunked start", request(http.MethodPost, base+"/uploads", token, `{"path":"big.bin","replace":true}`))
	denied("chunked part", request(http.MethodPut, base+"/uploads/up/parts/1?path=big.bin", token, ""))
	denied("chunked complete", request(http.MethodPost, base+"/uploads/up/complete", token, `{"path":"big.bin","parts":[{"number":1,"etag":"e"}]}`))
	denied("ticket", request(http.MethodPost, base+"/download", token, `{"path":"note.txt"}`))
	res := request(http.MethodPost, base, userToken(t, app, "strangerdebt"), `{"op":"list"}`)
	if res.status != http.StatusNotFound || bytes.Contains(res.body, []byte(namespaceOverdrawnMessage)) {
		t.Fatalf("non-writer: %d %s", res.status, res.body)
	}

	ns, err = app.FindRecordById("namespaces", ns.Id)
	if err != nil {
		t.Fatal(err)
	}
	ns.Set("credits", 0)
	if err = app.Save(ns); err != nil {
		t.Fatal(err)
	}
	res = request(http.MethodPost, base+"/download", token, `{"path":"note.txt"}`)
	if res.status != http.StatusOK {
		t.Fatalf("ticket: %d %s", res.status, res.body)
	}
	var ticket struct {
		URL string `json:"url"`
	}
	if err = json.Unmarshal(res.body, &ticket); err != nil || ticket.URL == "" {
		t.Fatalf("ticket url: %v %s", err, res.body)
	}
	ns, err = app.FindRecordById("namespaces", ns.Id)
	if err != nil {
		t.Fatal(err)
	}
	ns.Set("credits", -1)
	if err = app.Save(ns); err != nil {
		t.Fatal(err)
	}
	res = request(http.MethodGet, ticket.URL, "", "")
	if res.status != http.StatusForbidden || !bytes.Contains(res.body, []byte(namespaceOverdrawnMessage)) {
		t.Fatalf("redeem: %d %s", res.status, res.body)
	}
}
