package abcli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// serviceServer lists services as id:name:namespace and accepts a deploy of any service.
func serviceServer(t *testing.T, namespace string, services ...string) (*Client, *[]string) {
	t.Helper()
	var deployed []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/collections/services/records":
			if r.URL.Query().Get("fields") != "id,name" {
				t.Errorf("lookup asked for fields %q", r.URL.Query().Get("fields"))
			}
			want := r.URL.Query().Get("namespace")
			var items []string
			for _, svc := range services {
				parts := strings.Split(svc, ":")
				if want == "" || parts[2] == want {
					items = append(items, `{"id":"`+parts[0]+`","name":"`+parts[1]+`"}`)
				}
			}
			// One service per page, so the lookup has to follow pages.
			page := 0
			for _, c := range r.URL.Query().Get("page") {
				page = page*10 + int(c-'0')
			}
			if page <= len(items) {
				items = items[page-1 : page]
			} else {
				items = nil
			}
			io.WriteString(w, `{"items":[`+strings.Join(items, ",")+`]}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deploy"):
			deployed = append(deployed, strings.Split(r.URL.Path, "/")[3])
			io.WriteString(w, `{"id":"dep1","status":"pending"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "key", namespace, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client, &deployed
}

func TestServiceCommandsAcceptNames(t *testing.T) {
	old := servicePageSize
	servicePageSize = 1
	t.Cleanup(func() { servicePageSize = old })
	services := []string{"svc000000000001:web:ns0000000000001", "svc000000000002:mariadb:ns0000000000001", "svc000000000003:web:ns0000000000002"}
	deploy := func(client *Client, ref string) error {
		res, err := Run(context.Background(), []string{"services", "deploy", ref}, client, Options{})
		if err == nil {
			res.Body.Close()
		}
		return err
	}

	client, deployed := serviceServer(t, "ns0000000000001", services...)
	for _, ref := range []string{"mariadb", "svc000000000002", "web"} {
		if err := deploy(client, ref); err != nil {
			t.Fatalf("%s: %v", ref, err)
		}
	}
	if got := strings.Join(*deployed, ","); got != "svc000000000002,svc000000000002,svc000000000001" {
		t.Fatalf("deployed %s", got)
	}
	if err := deploy(client, "missing-app"); err == nil || !strings.Contains(err.Error(), `no service with the ID or name "missing-app"`) {
		t.Fatalf("missing service: %v", err)
	}

	// With no namespace selected, a name two namespaces share is ambiguous.
	client, _ = serviceServer(t, "", services...)
	if err := deploy(client, "web"); err == nil || !strings.Contains(err.Error(), "--namespace") {
		t.Fatalf("ambiguous name: %v", err)
	}
	if err := deploy(client, "mariadb"); err != nil {
		t.Fatalf("unique name across namespaces: %v", err)
	}
}

func TestOperationReadsAreReadLevel(t *testing.T) {
	catalog, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"namespaces service-options", "operations list", "operations inspect", "operations read", "operations read-table", "operation-runs list", "operation-runs get"} {
		cmd := catalog.commands[name]
		if !cmd.readOnly() || cmd.Level != "read" {
			t.Errorf("%s: readOnly %v at level %s; want read", name, cmd.readOnly(), cmd.Level)
		}
		if match := cmd.discoveryMatch(); match.Tool != MCPReadCommandTool {
			t.Errorf("%s: discovery names %s", name, match.Tool)
		}
	}
	if cmd := catalog.commands["operations invoke"]; cmd.readOnly() || cmd.Level != "write" {
		t.Error("operations invoke must stay Write")
	}
}
