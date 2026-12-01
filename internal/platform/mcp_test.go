package platform

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

	tools, err := reader.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 2 || tools.Tools[0].Name != "run_abcli_command" ||
		tools.Tools[1].Name != "run_abcli_ro_command" || !tools.Tools[1].Annotations.ReadOnlyHint {
		t.Fatalf("unexpected tool catalog: %+v", tools.Tools)
	}
	call := func(connection *mcp.ClientSession, tool string, wantError bool, contains string, args ...string) {
		t.Helper()
		result, err := connection.CallTool(ctx, &mcp.CallToolParams{
			Name: tool, Arguments: map[string]any{"args": args},
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError != wantError || len(result.Content) != 1 {
			t.Fatalf("unexpected tool result: %+v", result)
		}
		if text, ok := result.Content[0].(*mcp.TextContent); !ok || !strings.Contains(text.Text, contains) {
			t.Fatalf("expected %q, got %+v", contains, result.Content[0])
		}
	}
	const readTool = "run_abcli_ro_command"
	const writeTool = "run_abcli_command"
	call(reader, readTool, false, "services list", "services", "--help")
	call(reader, readTool, false, service.Id, "services", "list", "--per-page", "5")
	call(reader, readTool, false, namespace, "namespaces", "get")
	call(outsider, readTool, true, "404", "services", "get", service.Id)
	call(writer, readTool, true, "GET commands", "services", "update", service.Id, "--cell-count", "2")
	call(writer, readTool, true, "GET commands", "operations", "list", service.Id)
	call(reader, writeTool, true, "403", "services", "update", service.Id, "--cell-count", "2")
	call(writer, writeTool, true, "pass --data inline", "services", "update", service.Id, "--data", "@/tmp/mcp-input")
	call(writer, writeTool, true, "unknown flag", "namespaces", "update", "--file", "avatar=/tmp/mcp-input")
	call(writer, writeTool, false, `"cell_count":2`, "services", "update", service.Id, "--cell-count", "2")

	events, err := app.FindRecordsByFilter("activity_events", "resource_id = {:id}", "", 0, 0, map[string]any{"id": service.Id})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].GetString("actor_id") != write.ID {
		t.Fatalf("expected exactly one update attributed to the namespace key, got %v", events)
	}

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
