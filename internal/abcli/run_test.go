package abcli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRunUsesTheOpenAPIMapping(t *testing.T) {
	const namespace = "ns0000000000001"
	requests := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("the CLI did not send the namespace key")
		}
		requests <- r.Method + " " + r.URL.RequestURI()
		switch r.Method + " " + r.URL.Path {
		case "GET /api/collections/namespaces/records":
			io.WriteString(w, `{"items":[{"id":"ns0000000000001"}]}`)
		case "POST /api/collections/services/records":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			want := map[string]any{"namespace": namespace, "name": "web", "cell_count": float64(2), "stay_current": true}
			if !reflect.DeepEqual(body, want) {
				t.Errorf("got body %v, want %v", body, want)
			}
			io.WriteString(w, `{"id":"svc000000000001"}`)
		case "PATCH /api/collections/namespaces/records/" + namespace:
			file, _, err := r.FormFile("avatar")
			if err != nil {
				t.Error(err)
				http.Error(w, "missing upload", 400)
				return
			}
			defer file.Close()
			data, err := io.ReadAll(file)
			if err != nil || string(data) != "picture" {
				t.Errorf("unexpected uploaded data %q: %v", data, err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			io.WriteString(w, `{"items":[]}`)
		}
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "test-key", "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	run := func(args ...string) {
		t.Helper()
		result, err := Run(ctx, args, client, Options{Stdin: strings.NewReader("")})
		if err != nil {
			t.Fatal(err)
		}
		defer result.Body.Close()
		if _, err := io.Copy(io.Discard, result.Body); err != nil {
			t.Fatal(err)
		}
	}
	run("services", "list", "--per-page", "5", "--skip-total")
	run("services", "create", "--data", `{"name":"web","cell_count":1}`, "--cell-count", "2", "--stay-current")
	upload := filepath.Join(t.TempDir(), "avatar.png")
	if err := os.WriteFile(upload, []byte("picture"), 0600); err != nil {
		t.Fatal(err)
	}
	run("namespaces", "update", "--file", "avatar="+upload)
	want := []string{
		"GET /api/collections/services/records?perPage=5&skipTotal=true",
		"GET /api/collections/namespaces/records?fields=id,slug&perPage=2",
		"POST /api/collections/services/records",
		"PATCH /api/collections/namespaces/records/" + namespace,
	}
	var got []string
	for len(requests) != 0 {
		got = append(got, <-requests)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got requests %v, want %v", got, want)
	}
}

// A user key can reach several namespaces. --namespace picks one by slug or ID, and lists
// show every namespace until one is picked.
func TestRunSelectsANamespace(t *testing.T) {
	requests := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.RequestURI()
		switch r.Method + " " + r.URL.Path {
		case "GET /api/collections/namespaces/records":
			io.WriteString(w, `{"items":[{"id":"ns0000000000001","slug":"alice"},{"id":"ns0000000000002","slug":"acme"}]}`)
		case "POST /api/collections/services/records":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["namespace"] != "ns0000000000002" {
				t.Errorf("unexpected body %v: %v", body, err)
			}
			io.WriteString(w, `{"id":"svc000000000001"}`)
		default:
			io.WriteString(w, `{"items":[]}`)
		}
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "test-key", "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) error {
		t.Helper()
		result, err := Run(context.Background(), args, client, Options{})
		if err == nil {
			result.Body.Close()
		}
		return err
	}
	if err := run("services", "list"); err != nil {
		t.Fatal(err)
	}
	if err := run("services", "create", "--data", `{"name":"web"}`); err == nil || !strings.Contains(err.Error(), NamespaceEnv) {
		t.Fatalf("an ambiguous namespace gave %v", err)
	}
	if err := run("services", "create", "--data", `{"name":"web"}`, "--namespace", "acme"); err != nil {
		t.Fatal(err)
	}
	if err := run("services", "list", "--namespace", "ns0000000000002"); err != nil {
		t.Fatal(err)
	}
	if err := run("namespaces", "usage", "--namespace", "nobody"); err == nil || !strings.Contains(err.Error(), `"nobody"`) {
		t.Fatalf("an unknown namespace gave %v", err)
	}
	want := []string{
		"GET /api/collections/services/records",
		"GET /api/collections/namespaces/records?fields=id,slug&perPage=2",
		"GET /api/collections/namespaces/records?fields=id,slug&perPage=1000",
		"POST /api/collections/services/records",
		"GET /api/collections/namespaces/records?fields=id,slug&perPage=1000",
		"GET /api/collections/services/records?namespace=ns0000000000002",
		"GET /api/collections/namespaces/records?fields=id,slug&perPage=1000",
	}
	var got []string
	for len(requests) != 0 {
		got = append(got, <-requests)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got requests %v, want %v", got, want)
	}
}

func TestRunRejectsUnsupportedPathsAndRequests(t *testing.T) {
	client, err := NewClient(DefaultOrigin, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"request", "GET", "/api/collections/users/records"},
		{"services", "get", "../namespaces"},
		{"services", "update", "svc000000000001", "--data", "@/tmp/key"},
	} {
		if _, err := Run(context.Background(), args, client, Options{}); !errors.Is(err, ErrUsage) {
			t.Errorf("arguments %v gave %v", args, err)
		}
	}
	if _, err := client.request(context.Background(), http.MethodPatch, "/api/collections/services/records", "", "", nil, true); err == nil ||
		!strings.Contains(err.Error(), "only send GET or POST") {
		t.Fatalf("read-only HTTP check returned %v", err)
	}
}

// --fields trims record lists, and replaces the expansion human output asks for.
func TestRunFields(t *testing.T) {
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Query().Get("fields")+"|"+r.URL.Query().Get("expand"))
		io.WriteString(w, `{"items":[]}`)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "test-key", "ns0000000000001", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{FormatJSON, FormatHuman} {
		result, err := Run(context.Background(), []string{"services", "list", "--fields", "id,name,desired_state"}, client, Options{Format: format})
		if err != nil {
			t.Fatal(err)
		}
		result.Body.Close()
	}
	if want := []string{"id,name,desired_state|", "id,name,desired_state|"}; !reflect.DeepEqual(asked, want) {
		t.Fatalf("got %v, want %v", asked, want)
	}
}

func TestOperationsInvokeGeneratesRequestKey(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != "POST /api/services/svc000000000001/operations/admin.password/invoke" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		bodies = append(bodies, body)
		io.WriteString(w, `{"id":"run000000000001","request_key":"`+body["request_key"].(string)+`","status":"queued"}`)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "test-key", "ns0000000000001", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	base := []string{"operations", "invoke", "svc000000000001", "admin.password", "--data", `{"descriptor_hash":"abc","runtime_version":"ver000000000001","values":{"password":"example-only-password"}}`}
	result, err := Run(context.Background(), base, client, Options{})
	if err != nil {
		t.Fatal(err)
	}
	result.Body.Close()
	if len(bodies) != 1 {
		t.Fatalf("got %d requests", len(bodies))
	}
	key, _ := bodies[0]["request_key"].(string)
	if len(key) < 2 || key[0] < 'a' || key[0] > 'z' {
		t.Fatalf("generated request_key %q", key)
	}
	result, err = Run(context.Background(), append(base, "--request-key", "retry-key-1"), client, Options{})
	if err != nil {
		t.Fatal(err)
	}
	result.Body.Close()
	if bodies[1]["request_key"] != "retry-key-1" {
		t.Fatalf("explicit request_key not preserved: %v", bodies[1])
	}
	if bodies[0]["descriptor_hash"] != "abc" || bodies[1]["values"].(map[string]any)["password"] != "example-only-password" {
		t.Fatalf("invoke bodies: %#v", bodies)
	}
}

func TestReadOnlyAllowsSourceGrep(t *testing.T) {
	catalog, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	cmd, ok := catalog.commands["services source-grep"]
	if !ok || !cmd.readOnly() || cmd.Method != http.MethodPost || cmd.Level != "read" {
		t.Fatalf("services source-grep: method=%s level=%s readOnly=%t present=%t", cmd.Method, cmd.Level, ok && cmd.readOnly(), ok)
	}
	if !catalog.commands["services source-read"].readOnly() {
		t.Fatal("services source-read should be read-only")
	}
	if catalog.commands["services source-replace"].readOnly() {
		t.Fatal("services source-replace should not be read-only")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/services/svc000000000001/source/search" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
			return
		}
		io.WriteString(w, `{"source_filename":"main.js","revision":"abc","line_count":1,"lines":[]}`)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "test-key", "ns0000000000001", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	result, err := Run(context.Background(), []string{"services", "source-grep", "svc000000000001", "--pattern", "foo"}, client, Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	result.Body.Close()

	if _, err := Run(context.Background(), []string{"services", "source-replace", "svc000000000001", "--revision", "abc", "--old-string", "a", "--new-string", "b"}, client, Options{ReadOnly: true}); err == nil || !strings.Contains(err.Error(), "Read access level") {
		t.Fatalf("source-replace through read-only Run gave %v", err)
	}
	for _, method := range []string{http.MethodPatch, http.MethodPut, http.MethodDelete} {
		if _, err := client.request(context.Background(), method, "/api/collections/services/records", "", "", nil, true); err == nil || !strings.Contains(err.Error(), "only send GET or POST") {
			t.Fatalf("read-only %s check returned %v", method, err)
		}
	}
}
