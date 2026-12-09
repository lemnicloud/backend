package abcli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const githubTestNamespace = "ns0000000000001"

func newGitHubTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "key", githubTestNamespace, nil)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func runJSON(t *testing.T, client *Client, level string, args ...string) string {
	t.Helper()
	out, err := Run(context.Background(), args, client, Options{Level: level, Format: FormatJSON})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGitHubReadCommands(t *testing.T) {
	client := newGitHubTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/namespaces/" + githubTestNamespace + "/github/connections":
			_, _ = w.Write([]byte(`{"available":true,"install_url":"https://github.com/apps/angelbase/installations/new","items":[{"id":"conn1","account_login":"acme","account_type":"Organization","live":true,"revoked":false}]}`))
		case "/api/namespaces/" + githubTestNamespace + "/github/repositories":
			_, _ = w.Write([]byte(`{"installations":[{"id":"99","account_login":"acme","account_type":"Organization","truncated":false,"repositories":[{"id":"456","full_name":"acme/web","private":true,"default_branch":"main"}]}]}`))
		case "/api/namespaces/" + githubTestNamespace + "/github/repositories/456/refs":
			_, _ = w.Write([]byte(`{"default_branch":"main","branches":["main","release"],"tags":["v1"],"truncated":false}`))
		default:
			http.NotFound(w, r)
		}
	})

	var connections struct {
		Items []struct {
			AccountLogin string `json:"account_login"`
			Live         bool   `json:"live"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(runJSON(t, client, LevelRead, "github", "connections")), &connections); err != nil {
		t.Fatal(err)
	}
	if len(connections.Items) != 1 || connections.Items[0].AccountLogin != "acme" || !connections.Items[0].Live {
		t.Fatalf("connections = %+v", connections)
	}

	var repositories []struct {
		Account      string `json:"account"`
		Installation string `json:"installation"`
		FullName     string `json:"full_name"`
		Private      bool   `json:"private"`
	}
	if err := json.Unmarshal([]byte(runJSON(t, client, LevelWrite, "github", "repositories")), &repositories); err != nil {
		t.Fatal(err)
	}
	if len(repositories) != 1 || repositories[0].FullName != "acme/web" || repositories[0].Account != "acme" ||
		repositories[0].Installation != "99" || !repositories[0].Private {
		t.Fatalf("repositories = %+v", repositories)
	}

	var refs struct {
		DefaultBranch string   `json:"default_branch"`
		Branches      []string `json:"branches"`
		Tags          []string `json:"tags"`
	}
	if err := json.Unmarshal([]byte(runJSON(t, client, LevelWrite, "github", "refs", "acme/web")), &refs); err != nil {
		t.Fatal(err)
	}
	if refs.DefaultBranch != "main" || strings.Join(refs.Branches, ",") != "main,release" || strings.Join(refs.Tags, ",") != "v1" {
		t.Fatalf("refs = %+v", refs)
	}
}

func TestGitHubConnectionHints(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		expect string
	}{
		{"not configured", `{"available":false,"install_url":"","items":[]}`, "isn't configured"},
		{"nothing connected", `{"available":true,"install_url":"https://github.com/apps/angelbase/installations/new","items":[]}`, "No GitHub account is connected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newGitHubTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			})
			out, err := Run(context.Background(), []string{"github", "connections"}, client, Options{Level: LevelRead, Format: FormatHuman})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, tc.expect) {
				t.Fatalf("output = %q", out)
			}
		})
	}
}

func TestGitHubUnknownRepository(t *testing.T) {
	client := newGitHubTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/namespaces/"+githubTestNamespace+"/github/repositories" {
			_, _ = w.Write([]byte(`{"installations":[{"id":"99","account_login":"acme","account_type":"Organization","repositories":[{"id":"456","full_name":"acme/web","private":false,"default_branch":"main"}]}]}`))
			return
		}
		http.NotFound(w, r)
	})
	_, err := Run(context.Background(), []string{"github", "refs", "acme/missing"}, client, Options{Level: LevelWrite, Format: FormatJSON})
	if err == nil || !strings.Contains(err.Error(), "isn't available") {
		t.Fatalf("err = %v", err)
	}
}

// serviceCreateTestHandler serves the catalog and runtime calls service create makes before
// it posts the service. created receives the POST body.
func serviceCreateTestHandler(t *testing.T, created *map[string]any) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/platform/models":
			_, _ = w.Write([]byte(`[{"id":"model1","name":"Default","pool":"default","region":{"id":"r1","name":"sgp1"},"tiers":[{"id":"tier1","name":"x1"}],"runtimes":[{"id":"rt1","name":"Node.js 24","slug":"node-24"}]}]`))
		case r.URL.Path == "/api/platform/runtimes":
			_, _ = w.Write([]byte(`{"id":"rt1","name":"Node.js 24","slug":"node-24","default_port":3000}`))
		case r.URL.Path == "/api/namespaces/"+githubTestNamespace+"/github/repositories":
			_, _ = w.Write([]byte(`{"installations":[{"id":"99","account_login":"acme","account_type":"Organization","repositories":[{"id":"456","full_name":"acme/web","private":true,"default_branch":"main"}]}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/collections/services/records":
			if err := json.NewDecoder(r.Body).Decode(created); err != nil {
				t.Errorf("decode create body: %v", err)
			}
			_, _ = w.Write([]byte(`{"id":"svc1"}`))
		default:
			http.NotFound(w, r)
		}
	}
}

func TestServiceCreateGitHubBody(t *testing.T) {
	var created map[string]any
	client := newGitHubTestClient(t, serviceCreateTestHandler(t, &created))
	runJSON(t, client, LevelWrite, "service", "create", "web", "--runtime", "node-24", "--tier", "x1",
		"--github-repo", "acme/web", "--ref", "main", "--root-dir", "apps/web", "--auto-deploy=false")

	if created["git_provider"] != "github" || created["git_installation"] != "99" || created["git_repo_id"] != "456" {
		t.Fatalf("source fields = %+v", created)
	}
	if created["ref"] != "main" || created["root_dir"] != "apps/web" || created["auto_deploy"] != false {
		t.Fatalf("deploy fields = %+v", created)
	}
	if _, ok := created["git_secret"]; ok {
		t.Fatalf("git_secret leaked into a GitHub service: %+v", created)
	}
	if _, ok := created["repo_url"]; ok {
		t.Fatalf("repo_url should be filled by the backend: %+v", created)
	}
}

func TestServiceCreateGitHubAutoDeployDefault(t *testing.T) {
	var created map[string]any
	client := newGitHubTestClient(t, serviceCreateTestHandler(t, &created))
	runJSON(t, client, LevelWrite, "service", "create", "web", "--runtime", "node-24", "--tier", "x1", "--github-repo", "acme/web")
	if _, ok := created["auto_deploy"]; ok {
		t.Fatalf("omitted --auto-deploy should keep the backend default: %+v", created)
	}
}

func TestServiceCreateGitHubConflicts(t *testing.T) {
	var created map[string]any
	client := newGitHubTestClient(t, serviceCreateTestHandler(t, &created))
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"repo and github", []string{"service", "create", "web", "--runtime", "node-24", "--tier", "x1", "--repo", "https://git.example.com/acme/web.git", "--github-repo", "acme/web"}, "can't be used together"},
		{"github secret", []string{"service", "create", "web", "--runtime", "node-24", "--tier", "x1", "--github-repo", "acme/web", "--git-secret", "deploy"}, "don't pass --git-secret"},
		{"auto deploy git", []string{"service", "create", "web", "--runtime", "node-24", "--tier", "x1", "--repo", "https://git.example.com/acme/web.git", "--auto-deploy"}, "only for GitHub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Run(context.Background(), tc.args, client, Options{Level: LevelWrite, Format: FormatJSON})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func newServiceUpdateFixture(t *testing.T, current map[string]any) (*Client, *map[string]any) {
	t.Helper()
	patched := &map[string]any{}
	client := newGitHubTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/namespaces/"+githubTestNamespace+"/resolve":
			_, _ = w.Write([]byte(`{"id":"svc1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/collections/services/records/svc1":
			_ = json.NewEncoder(w).Encode(current)
		case r.URL.Path == "/api/namespaces/"+githubTestNamespace+"/github/repositories":
			_, _ = w.Write([]byte(`{"installations":[{"id":"99","account_login":"acme","account_type":"Organization","repositories":[{"id":"456","full_name":"acme/web","private":true,"default_branch":"main"}]}]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/collections/services/records/svc1":
			if err := json.NewDecoder(r.Body).Decode(patched); err != nil {
				t.Errorf("decode patch body: %v", err)
			}
			_, _ = w.Write([]byte(`{"id":"svc1"}`))
		default:
			http.NotFound(w, r)
		}
	})
	return client, patched
}

func TestServiceUpdateGitHubSource(t *testing.T) {
	t.Run("github to git", func(t *testing.T) {
		client, patched := newServiceUpdateFixture(t, map[string]any{
			"id": "svc1", "git_provider": "github", "git_installation": "99", "git_repo_id": "456",
			"repo_url": "https://github.com/acme/web.git", "runtime": "rt1", "region_name": "sgp1", "tier_name": "x1", "type": "web",
		})
		runJSON(t, client, LevelWrite, "service", "update", "web", "--repo", "https://git.example.com/acme/web.git")
		if (*patched)["git_provider"] != "git" || (*patched)["repo_url"] != "https://git.example.com/acme/web.git" {
			t.Fatalf("body = %+v", *patched)
		}
	})

	t.Run("git to github", func(t *testing.T) {
		client, patched := newServiceUpdateFixture(t, map[string]any{
			"id": "svc1", "git_provider": "git", "repo_url": "https://git.example.com/acme/web.git",
			"runtime": "rt1", "region_name": "sgp1", "tier_name": "x1", "type": "web",
		})
		runJSON(t, client, LevelWrite, "service", "update", "web", "--github-repo", "acme/web")
		if (*patched)["git_provider"] != "github" || (*patched)["git_installation"] != "99" || (*patched)["git_repo_id"] != "456" {
			t.Fatalf("body = %+v", *patched)
		}
	})
}

func TestServiceUpdateAutoDeploy(t *testing.T) {
	t.Run("turn off", func(t *testing.T) {
		client, patched := newServiceUpdateFixture(t, map[string]any{
			"id": "svc1", "git_provider": "github", "git_installation": "99", "git_repo_id": "456",
			"repo_url": "https://github.com/acme/web.git", "runtime": "rt1", "region_name": "sgp1", "tier_name": "x1", "type": "web",
		})
		runJSON(t, client, LevelWrite, "service", "update", "web", "--auto-deploy=false")
		if (*patched)["auto_deploy"] != false {
			t.Fatalf("body = %+v", *patched)
		}
		if _, ok := (*patched)["git_provider"]; ok {
			t.Fatalf("auto-deploy alone should not resend the source: %+v", *patched)
		}
	})

	t.Run("git service", func(t *testing.T) {
		client, _ := newServiceUpdateFixture(t, map[string]any{
			"id": "svc1", "git_provider": "git", "repo_url": "https://git.example.com/acme/web.git",
			"runtime": "rt1", "region_name": "sgp1", "tier_name": "x1", "type": "web",
		})
		_, err := Run(context.Background(), []string{"service", "update", "web", "--auto-deploy"}, client, Options{Level: LevelWrite, Format: FormatJSON})
		if err == nil || !strings.Contains(err.Error(), "only for GitHub") {
			t.Fatalf("err = %v", err)
		}
	})
}
