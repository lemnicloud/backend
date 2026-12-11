package abcli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// namespaceServer serves the namespaces a key reaches and records the namespace
// each list and lookup asked for.
func namespaceServer(t *testing.T, namespaces string) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/collections/namespaces/records":
			_, _ = w.Write([]byte(namespaces))
		case strings.HasPrefix(r.URL.Path, "/api/collections/"):
			mu.Lock()
			seen = append(seen, r.URL.Path+" namespace="+r.URL.Query().Get("namespace"))
			mu.Unlock()
			_, _ = w.Write([]byte(`{"items":[]}`))
		case strings.HasPrefix(r.URL.Path, "/api/namespaces/"):
			mu.Lock()
			seen = append(seen, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not found."}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "key", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return client, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := seen
		seen = nil
		return out
	}
}

const oneNamespace = `{"items":[{"id":"ns0000000000001","slug":"mine"}]}`

func TestChosenNamespaceMustBeReachable(t *testing.T) {
	client, seen := namespaceServer(t, oneNamespace)
	ctx := context.Background()
	lists := [][]string{{"service", "list"}, {"volume", "list"}, {"network", "list"}, {"domain", "list"}}
	for _, list := range lists {
		// No namespace, or the key's own by slug or ID, anywhere on the line.
		for _, args := range [][]string{
			list,
			append([]string{"--namespace", "mine"}, list...),
			append(append([]string{}, list...), "--namespace", "mine"),
			append([]string{"-n", "ns0000000000001"}, list...),
		} {
			if _, err := Run(ctx, args, client, Options{Level: LevelRead}); err != nil {
				t.Fatalf("%v: %v", args, err)
			}
			if got := seen(); len(got) != 1 || !strings.HasSuffix(got[0], "namespace=ns0000000000001") {
				t.Fatalf("%v filtered by %v", args, got)
			}
		}
		// A namespace the key does not reach is refused, never an unfiltered list.
		for _, args := range [][]string{
			append([]string{"--namespace", "zzgibberish"}, list...),
			append(append([]string{}, list...), "--namespace", "zzgibberish"),
		} {
			_, err := Run(ctx, args, client, Options{Level: LevelRead})
			if err == nil || !strings.Contains(err.Error(), `does not reach namespace "zzgibberish"`) {
				t.Fatalf("%v: err = %v", args, err)
			}
			if got := seen(); len(got) != 0 {
				t.Fatalf("%v still listed: %v", args, got)
			}
		}
	}
}

func TestListSpansNamespacesWhenNoneChosen(t *testing.T) {
	client, seen := namespaceServer(t, `{"items":[{"id":"ns0000000000001","slug":"one"},{"id":"ns0000000000002","slug":"two"}]}`)
	if _, err := Run(context.Background(), []string{"service", "list"}, client, Options{Level: LevelRead}); err != nil {
		t.Fatal(err)
	}
	if got := seen(); len(got) != 1 || !strings.HasSuffix(got[0], "namespace=") {
		t.Fatalf("unfiltered list = %v", got)
	}
	if _, err := Run(context.Background(), []string{"service", "show", "web"}, client, Options{Level: LevelRead}); err == nil || !strings.Contains(err.Error(), "several namespaces") {
		t.Fatalf("show without a namespace: %v", err)
	}
}

// action run resolves its service in the chosen namespace wherever the flag is.
func TestActionRunNamespaceAnywhere(t *testing.T) {
	client, seen := namespaceServer(t, `{"items":[{"id":"ns0000000000001","slug":"one"},{"id":"ns0000000000002","slug":"two"}]}`)
	for _, args := range [][]string{
		{"--namespace", "two", "action", "run", "pg", "admin.password"},
		{"action", "run", "--namespace", "two", "pg", "admin.password"},
		{"action", "run", "pg", "-n", "two", "admin.password"},
		{"action", "run", "pg", "admin.password", "--password", "x", "--namespace=two"},
	} {
		_, err := Run(context.Background(), args, client, Options{Level: LevelWrite})
		if err == nil {
			t.Fatalf("%v: the fake server has no services", args)
		}
		got := seen()
		if len(got) == 0 || !strings.HasPrefix(got[0], "/api/namespaces/ns0000000000002/") {
			t.Fatalf("%v looked up %v (err %v)", args, got, err)
		}
	}
	if _, err := Run(context.Background(), []string{"action", "run", "pg", "admin.password", "--namespace", "zzgibberish"}, client, Options{Level: LevelWrite}); err == nil || !strings.Contains(err.Error(), "does not reach") {
		t.Fatalf("unknown namespace: %v", err)
	}
}
