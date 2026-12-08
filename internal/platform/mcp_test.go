package platform

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"angelcloud/backend/internal/apiformat"
	"angelcloud/backend/internal/skills"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpTestTransport string

func (token mcpTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(token))
	return http.DefaultTransport.RoundTrip(r)
}

func TestHostedMCP(t *testing.T) {
	app := newApp(t)
	service, _, _ := deployFixture(t, app, 1)
	namespace := service.GetString("namespace")
	session := userToken(t, app, "erin")
	read := issueKey(t, app, session, namespace, levelRead)
	write := issueKey(t, app, session, namespace, levelWrite)
	stranger, err := newUser(t, app, "mcp-stranger")
	if err != nil {
		t.Fatal(err)
	}
	other, err := app.FindFirstRecordByData("namespaces", "personal_for", stranger.Id)
	if err != nil {
		t.Fatal(err)
	}
	foreign := issueKey(t, app, userToken(t, app, "mcp-stranger"), other.Id, levelRead)

	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.OnServe().Trigger(&core.ServeEvent{App: app, Router: router}); err != nil {
		t.Fatal(err)
	}
	mux, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(mux)
	t.Cleanup(httpServer.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	connect := func(token string) *mcp.ClientSession {
		t.Helper()
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		connection, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: httpServer.URL + mcpPath, HTTPClient: &http.Client{Transport: mcpTestTransport(token)},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = connection.Close() })
		return connection
	}
	legacy, err := http.NewRequestWithContext(ctx, http.MethodPost, httpServer.URL+mcpPath,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	legacy.Header.Set("Accept", "application/json, text/event-stream")
	legacy.Header.Set("Content-Type", "application/json")
	legacy.Header.Set("Authorization", "Bearer "+read.Token)
	initialized, err := http.DefaultClient.Do(legacy)
	if err != nil {
		t.Fatal(err)
	}
	initialized.Body.Close()
	if initialized.StatusCode != http.StatusOK || initialized.Header.Get("Mcp-Session-Id") != "" {
		t.Fatalf("expected a stateless legacy initialize response, got %d and headers %v", initialized.StatusCode, initialized.Header)
	}

	reader := connect(read.Token)
	writer := connect(write.Token)
	outsider := connect(foreign.Token)

	info := reader.InitializeResult().ServerInfo
	origin := configuredOAuthIssuer()
	if info == nil || info.Name != "angelbase" || info.Title != "angelbase" || info.Description != "Deploy and manage apps and services on angelbase." ||
		info.Version != "0.1.0" || info.WebsiteURL != origin || len(info.Icons) != 3 ||
		info.Icons[0].Source != origin+"/icon-512x512.png" || info.Icons[1].Source != origin+"/apple-touch-icon.png" ||
		info.Icons[2].Source != origin+"/favicon.svg" {
		t.Fatalf("unexpected MCP server info: %+v", info)
	}

	tools, err := reader.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	const discoveryTool = "discover_abcli_commands"
	const readTool = "run_abcli_read_command"
	const writeTool = "run_abcli_write_command"
	const deleteTool = "run_abcli_delete_command"
	const skillTool = "load_abcli_skill"
	byName := map[string]*mcp.Tool{}
	for _, tool := range tools.Tools {
		byName[tool.Name] = tool
	}
	if len(tools.Tools) != 5 || byName[discoveryTool] == nil || byName[skillTool] == nil ||
		!byName[readTool].Annotations.ReadOnlyHint ||
		byName[writeTool].Annotations.ReadOnlyHint || *byName[writeTool].Annotations.DestructiveHint ||
		byName[deleteTool].Annotations.ReadOnlyHint || !*byName[deleteTool].Annotations.DestructiveHint {
		t.Fatalf("unexpected tool catalog: %+v", tools.Tools)
	}
	// load_abcli_skill lists every skill with its description, so agents need no listing call.
	allSkills, err := skills.All()
	if err != nil || len(allSkills) < 2 {
		t.Fatalf("skills: %v", err)
	}
	for _, skill := range allSkills {
		if !strings.Contains(byName[skillTool].Description, "- "+skill.Name+": "+skill.Description) {
			t.Fatalf("load_abcli_skill description omits %s: %s", skill.Name, byName[skillTool].Description)
		}
	}
	invoke := func(connection *mcp.ClientSession, tool string, arguments map[string]any, wantError bool) string {
		t.Helper()
		result, err := connection.CallTool(ctx, &mcp.CallToolParams{
			Name: tool, Arguments: arguments,
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError != wantError || len(result.Content) != 1 {
			detail := ""
			if len(result.Content) == 1 {
				if text, ok := result.Content[0].(*mcp.TextContent); ok {
					detail = text.Text
				}
			}
			t.Fatalf("unexpected tool result for %v (error %v): %s", arguments, result.IsError, detail)
		}
		text, ok := result.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("expected text, got %+v", result.Content[0])
		}
		return text.Text
	}
	call := func(connection *mcp.ClientSession, tool string, wantError bool, contains string, args ...string) string {
		t.Helper()
		text := invoke(connection, tool, map[string]any{"args": args}, wantError)
		if !strings.Contains(text, contains) {
			t.Fatalf("%v: expected %q, got %s", args, contains, text)
		}
		return text
	}
	if text := invoke(reader, skillTool, map[string]any{"name": "service-deploy"}, false); !strings.Contains(text, "# Deploy a service") {
		t.Fatalf("load_abcli_skill returned %q", text)
	}
	// Any credential may read skills, including another namespace's key.
	if text := invoke(outsider, skillTool, map[string]any{"name": "service-source-edit"}, false); !strings.HasPrefix(text, "---\nname: service-source-edit\n") {
		t.Fatalf("load_abcli_skill returned %q", text)
	}
	invoke(reader, skillTool, map[string]any{"name": "missing"}, true)
	invoke(reader, discoveryTool, map[string]any{}, true)
	invoke(reader, discoveryTool, map[string]any{"query": 1}, true)
	discover := func(query string, target any) {
		t.Helper()
		text := invoke(reader, discoveryTool, map[string]any{"query": query}, false)
		raw, err := apiformat.Decode([]byte(text), apiformat.TOON)
		if err != nil {
			t.Fatalf("decode discovery response: %v\n%s", err, text)
		}
		if err := json.Unmarshal(raw, target); err != nil {
			t.Fatalf("read discovery response: %v\n%s", err, text)
		}
	}
	var catalog struct{ Nouns []struct{ Noun string } }
	discover("", &catalog)
	if len(catalog.Nouns) < 10 {
		t.Fatalf("noun catalog: %+v", catalog)
	}
	var matches struct {
		Commands []struct{ Command, Tool, Usage string }
	}
	discover("service", &matches)
	if len(matches.Commands) < 5 || !strings.HasPrefix(matches.Commands[0].Command, "service ") {
		t.Fatalf("unexpected noun commands: %+v", matches)
	}
	discover("services", &matches)
	if len(matches.Commands) < 5 {
		t.Fatalf("plural noun: %+v", matches)
	}
	has := func(command string) bool {
		for _, m := range matches.Commands {
			if m.Command == command {
				return true
			}
		}
		return false
	}
	discover("check the 502s", &matches)
	if len(matches.Commands) == 0 || len(matches.Commands) > 5 || !has("service logs") {
		t.Fatalf("search for 502s: %+v", matches)
	}
	discover("stop a service", &matches)
	if len(matches.Commands) == 0 || matches.Commands[0].Command != "service stop" || has("service delete") {
		t.Fatalf("search for stop: %+v", matches)
	}
	discover("delete a volume", &matches)
	if !has("volume delete") {
		t.Fatalf("search for delete: %+v", matches)
	}
	discover("zzzznomatch", &matches)
	if len(matches.Commands) != 0 {
		t.Fatalf("expected no matches, got %+v", matches)
	}
	var deploy struct {
		Command, Tool, Access, Usage string
		Flags                        []struct{ Flag string }
		ExampleArgs                  [][]string `json:"example_args"`
	}
	discover(" SERVICE   DEPLOY ", &deploy)
	if deploy.Command != "service deploy" || deploy.Tool != writeTool || deploy.Access != "Write" || !strings.Contains(deploy.Usage, "<service>") ||
		len(deploy.ExampleArgs) == 0 || deploy.ExampleArgs[0][0] != "service" {
		t.Fatalf("unexpected command details: %+v", deploy)
	}
	discover("volume delete", &deploy)
	if deploy.Tool != deleteTool {
		t.Fatalf("volume delete runs with %s", deploy.Tool)
	}

	name := service.GetString("name")
	call(reader, readTool, false, "deploy", "service", "--help")
	call(reader, readTool, false, name, "service", "list")
	call(reader, readTool, false, "id: "+service.Id, "service", "show", name, "--no-check")
	call(reader, readTool, false, "id: "+service.Id, "services", "show", service.Id, "--no-check")
	call(outsider, readTool, true, "No service", "service", "show", name)
	call(reader, readTool, false, "items", "action", "runs", name)
	// Each tool runs only its own level and names the right one.
	call(writer, readTool, true, writeTool, "service", "scale", name, "2")
	call(writer, deleteTool, true, writeTool, "service", "scale", name, "2")
	call(writer, writeTool, true, deleteTool, "service", "delete", name, "--yes")
	call(reader, writeTool, true, "403", "service", "scale", name, "2")
	call(writer, writeTool, false, "cell_count: 2", "service", "scale", name, "2")
	call(writer, writeTool, true, "unknown flag", "service", "update", name, "--cell-count", "2")
	call(writer, writeTool, true, "--source-code", "service", "update", name, "--source-file", "/etc/hosts")

	events, err := app.FindRecordsByFilter("activity_events", "resource_id = {:id}", "", 0, 0, map[string]any{"id": service.Id})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].GetString("actor_id") != write.ID {
		t.Fatalf("expected exactly one update attributed to the namespace key, got %v", events)
	}

	service, err = app.FindRecordById("services", service.Id)
	if err != nil {
		t.Fatal(err)
	}
	service.Set("repo_url", "")
	service.Set("source_filename", "main.js")
	service.Set("source_code", "first\n  change me  \nlast\n")
	if err := app.Save(service); err != nil {
		t.Fatal(err)
	}
	var source sourcePage
	rawSource := invoke(reader, readTool, map[string]any{"args": []string{"source", "show", name, "--start-line", "2", "--limit", "1", "--format", "json"}}, false)
	if err := json.Unmarshal([]byte(rawSource), &source); err != nil || len(source.Lines) != 1 || source.Lines[0].Text != "  change me  " || source.Revision == "" {
		t.Fatalf("source read through MCP: %s (%v)", rawSource, err)
	}
	call(reader, readTool, false, "change me", "source", "grep", name, "change me", "--context", "1")
	edit := []string{"source", "replace", name, "--revision", source.Revision, "--old", "  change me  ", "--new", "  changed  "}
	call(reader, writeTool, true, "403", edit...)
	call(writer, writeTool, false, "  changed  ", edit...)
	call(writer, writeTool, true, "409", edit...)
	call(reader, readTool, false, "  changed  ", "source", "show", name)

	checkStatus := func(token, origin string, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+mcpPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("status %d, want %d", res.StatusCode, want)
		}
	}
	checkStatus("", "", http.StatusUnauthorized)
	checkStatus(session, "", http.StatusUnauthorized)
	checkStatus(read.Token, "https://example.com", http.StatusForbidden)
	checkStatus(read.Token, "", http.StatusMethodNotAllowed)
	activityCall(t, app, session, http.MethodDelete, "/api/namespaces/"+namespace+"/api-keys/"+read.ID, "", http.StatusNoContent)
	checkStatus(read.Token, "", http.StatusUnauthorized)
}

func TestMCPDocsRedirect(t *testing.T) {
	app := newApp(t)
	service, _, _ := deployFixture(t, app, 1)
	session := userToken(t, app, "erin")
	key := issueKey(t, app, session, service.GetString("namespace"), levelRead)

	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.OnServe().Trigger(&core.ServeEvent{App: app, Router: router}); err != nil {
		t.Fatal(err)
	}
	mux, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(mux)
	t.Cleanup(httpServer.Close)

	challenge := `Bearer resource_metadata="` + oauthIssuer + oauthResourceMetadata + `/mcp"`
	browserAccept := "text/html,application/xhtml+xml,application/xml;q=0.9,image/jxl,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;q=b3;q=0.7"

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	call := func(t *testing.T, method, accept, authorization string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, httpServer.URL+mcpPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		return res
	}

	t.Run("browser Accept redirects to docs", func(t *testing.T) {
		res := call(t, http.MethodGet, browserAccept, "")
		if res.StatusCode != http.StatusFound {
			t.Fatalf("status %d, want %d", res.StatusCode, http.StatusFound)
		}
		if loc := res.Header.Get("Location"); loc != mcpDocsPath {
			t.Fatalf("Location %q, want %q", loc, mcpDocsPath)
		}
	})

	t.Run("short HTML Accept redirects to docs", func(t *testing.T) {
		res := call(t, http.MethodGet, "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8", "")
		if res.StatusCode != http.StatusFound || res.Header.Get("Location") != mcpDocsPath {
			t.Fatalf("status %d Location %q", res.StatusCode, res.Header.Get("Location"))
		}
	})

	assertUnauthorized := func(t *testing.T, res *http.Response) {
		t.Helper()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status %d, want %d", res.StatusCode, http.StatusUnauthorized)
		}
		if got := res.Header.Get("WWW-Authenticate"); got != challenge {
			t.Fatalf("WWW-Authenticate %q, want %q", got, challenge)
		}
	}

	for _, accept := range []string{"text/event-stream", "application/json", "application/json, text/event-stream", "*/*", ""} {
		t.Run("GET Accept "+accept, func(t *testing.T) {
			assertUnauthorized(t, call(t, http.MethodGet, accept, ""))
		})
	}

	t.Run("POST with HTML Accept stays unauthorized", func(t *testing.T) {
		assertUnauthorized(t, call(t, http.MethodPost, browserAccept, ""))
	})

	t.Run("authenticated GET does not redirect", func(t *testing.T) {
		res := call(t, http.MethodGet, browserAccept, "Bearer "+key.Token)
		if res.StatusCode == http.StatusFound || res.Header.Get("Location") == mcpDocsPath {
			t.Fatalf("redirected authenticated GET to %q", res.Header.Get("Location"))
		}
	})
}

func TestHostedMCPRuntimeSkills(t *testing.T) {
	app := newApp(t)
	service, _, _ := deployFixture(t, app, 1)
	namespace := service.GetString("namespace")
	session := userToken(t, app, "erin")
	key := issueKey(t, app, session, namespace, levelRead)
	rt, err := app.FindRecordById("runtimes", service.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	pools := rt.GetStringSlice("pools")
	if len(pools) == 0 {
		t.Fatal("fixture runtime has no pool")
	}
	phpSkill := testRuntimeSkillMarkdown("php-8", "# Use this runtime\n\nWalk post_install_operations in order.")
	php := mustCreate(t, app, "runtimes", map[string]any{
		"name": "php-8", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": pools,
		"enabled": true, "skill": phpSkill,
	})
	mustCreate(t, app, "runtimes", map[string]any{
		"name": "empty-skill", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": pools,
		"enabled": true, "skill": "   ",
	})
	legacySkill := testRuntimeSkillMarkdown("legacy-app", "# Legacy runtime\n\nStill used by existing services.")
	mustCreate(t, app, "runtimes", map[string]any{
		"name": "legacy-app", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": pools,
		"enabled": false, "skill": legacySkill,
	})

	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.OnServe().Trigger(&core.ServeEvent{App: app, Router: router}); err != nil {
		t.Fatal(err)
	}
	mux, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(mux)
	t.Cleanup(httpServer.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	connection, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: httpServer.URL + mcpPath, HTTPClient: &http.Client{Transport: mcpTestTransport(key.Token)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })

	invoke := func(name string, wantError bool) string {
		t.Helper()
		result, err := connection.CallTool(ctx, &mcp.CallToolParams{
			Name: "load_abcli_skill", Arguments: map[string]any{"name": name},
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError != wantError || len(result.Content) != 1 {
			t.Fatalf("unexpected tool result for %s: %+v", name, result)
		}
		text, ok := result.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("expected text, got %+v", result.Content[0])
		}
		return text.Text
	}
	listed := func() string {
		t.Helper()
		tools, err := connection.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(tools.Tools) != 5 || tools.Tools[1].Name != "load_abcli_skill" {
			t.Fatalf("unexpected tool catalog: %+v", tools.Tools)
		}
		return tools.Tools[1].Description
	}

	description := listed()
	allSkills, err := skills.All()
	if err != nil {
		t.Fatal(err)
	}
	for _, skill := range allSkills {
		if !strings.Contains(description, "- "+skill.Name+": "+skill.Description) {
			t.Fatalf("load_abcli_skill description omits static skill %s: %s", skill.Name, description)
		}
	}
	if !strings.Contains(description, "- use-runtime-php-8: Follow this runtime's first-setup operations after deploy. Use when creating or operating a service on this runtime.") {
		t.Fatalf("load_abcli_skill description omits use-runtime-php-8: %s", description)
	}
	if !strings.Contains(description, "- use-runtime-legacy-app: Follow this runtime's first-setup operations after deploy. Use when creating or operating a service on this runtime.") {
		t.Fatalf("load_abcli_skill description omits disabled runtime skill: %s", description)
	}
	for _, name := range []string{"use-runtime-none", "use-runtime-empty-skill"} {
		if strings.Contains(description, name) {
			t.Fatalf("load_abcli_skill listed empty skill %s: %s", name, description)
		}
	}

	if text := invoke("use-runtime-php-8", false); !strings.HasPrefix(text, "---\nname: use-runtime-php-8\n") || !strings.Contains(text, "# Use this runtime") {
		t.Fatalf("load_abcli_skill returned %q", text)
	}
	if text := invoke("service-deploy", false); !strings.Contains(text, "# Deploy a service") {
		t.Fatalf("static load_abcli_skill returned %q", text)
	}
	if text := invoke("use-runtime-legacy-app", false); !strings.Contains(text, "# Legacy runtime") {
		t.Fatalf("disabled runtime skill returned %q", text)
	}
	for _, name := range []string{"missing", "use_runtime_missing", "use_runtime_php_8", "using-runtime-php-8", "use-runtime-missing", "use_runtime_php-8", "use-runtime-none", "use-runtime-empty-skill"} {
		if text := invoke(name, true); !strings.Contains(text, "unknown skill") {
			t.Fatalf("rejected %s with %q", name, text)
		}
	}

	nodeSkill := testRuntimeSkillMarkdown("node-22", "# Node runtime\n\nUse this runtime.")
	mustCreate(t, app, "runtimes", map[string]any{
		"name": "node-22", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": pools,
		"enabled": true, "skill": nodeSkill,
	})
	description = listed()
	if !strings.Contains(description, "- use-runtime-node-22: Follow this runtime's first-setup operations after deploy. Use when creating or operating a service on this runtime.") {
		t.Fatalf("load_abcli_skill did not pick up a newly added runtime skill: %s", description)
	}
	if text := invoke("use-runtime-node-22", false); !strings.Contains(text, "# Node runtime") {
		t.Fatalf("new runtime skill returned %q", text)
	}

	php.Set("skill", "")
	if err := app.Save(php); err != nil {
		t.Fatal(err)
	}
	description = listed()
	if strings.Contains(description, "use-runtime-php-8") {
		t.Fatalf("cleared skill still listed: %s", description)
	}
	invoke("use-runtime-php-8", true)

	if _, err := app.DB().Update("runtimes", dbx.Params{"skill": "not a skill"}, dbx.HashExp{"id": php.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	description = listed()
	if strings.Contains(description, "use-runtime-php-8") {
		t.Fatalf("invalid skill was listed: %s", description)
	}
	for _, skill := range allSkills {
		if !strings.Contains(description, "- "+skill.Name+": "+skill.Description) {
			t.Fatalf("invalid runtime skill hid static skill %s: %s", skill.Name, description)
		}
	}
	invoke("use-runtime-php-8", true)
}
