package abcli

import (
	"net/http"
	"strings"
	"sync"
	"testing"
)

// Page domains go to the page's endpoints: add with --page, and the hostname commands find
// the owner from the domain record.
func TestPageDomainCommands(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	client := newGitHubTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/namespaces/"+githubTestNamespace+"/resolve" && r.URL.Query().Get("kind") == "page":
			_, _ = w.Write([]byte(`{"id":"page00000000001"}`))
		case r.URL.Path == "/api/namespaces/"+githubTestNamespace+"/resolve" && r.URL.Query().Get("kind") == "domain":
			_, _ = w.Write([]byte(`{"id":"domain000000001"}`))
		case r.URL.Path == "/api/collections/domains/records/domain000000001":
			_, _ = w.Write([]byte(`{"service":"","page":"page00000000001"}`))
		default:
			_, _ = w.Write([]byte(`{"id":"domain000000001","hostname":"docs.example.com"}`))
		}
	})
	runJSON(t, client, LevelWrite, "domain", "add", "blog", "docs.example.com", "--page")
	runJSON(t, client, LevelWrite, "domain", "check", "docs.example.com")
	runJSON(t, client, LevelWrite, "domain", "redirect", "docs.example.com")
	got := strings.Join(calls, "\n")
	for _, want := range []string{
		"POST /api/pages/page00000000001/domains",
		"POST /api/pages/page00000000001/domains/domain000000001/check",
		"PUT /api/pages/page00000000001/domains/domain000000001/redirect",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in calls:\n%s", want, got)
		}
	}
}
