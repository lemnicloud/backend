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
		"GET /api/collections/namespaces/records?perPage=1",
		"POST /api/collections/services/records",
		"GET /api/collections/namespaces/records?perPage=1",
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
		!strings.Contains(err.Error(), "only send GET") {
		t.Fatalf("read-only HTTP check returned %v", err)
	}
}
