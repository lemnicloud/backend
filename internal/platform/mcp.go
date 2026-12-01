package platform

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	"angelcloud/backend/internal/abcli"
	"angelcloud/backend/internal/skills"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpPath = "/mcp"
const mcpAPIKey = "angelbaseMCPAPIKey"
const mcpOutputLimit = 64 << 10

type mcpClientContext struct{}

func (p *Platform) bindMCP(se *core.ServeEvent) {
	server := mcp.NewServer(&mcp.Implementation{
		Name:       "angelbase",
		Version:    "0.1.0",
		WebsiteURL: p.oauthIssuer,
		Icons: []mcp.Icon{
			{Source: p.oauthIssuer + "/apple-touch-icon.png", MIMEType: "image/png", Sizes: []string{"180x180"}},
			{Source: p.oauthIssuer + "/favicon.svg", MIMEType: "image/svg+xml", Sizes: []string{"any"}},
		},
	}, &mcp.ServerOptions{
		Instructions: `When a task matches a skill listed in load_skill, load that skill first and follow it. A skill already loaded in this conversation stays valid: reuse it instead of loading it again, even when another skill refers to it. Use discover_abcli_commands before executing an unfamiliar command. Pass an intent, a resource name, or an exact command name as query. An empty query lists resources. For a search result, look up its exact command name for syntax, then follow the tool and access level in the result. Pass one string per argument, without the abcli executable. If the API key reaches several namespaces, add "--namespace" and a namespace slug or ID; "namespaces list" shows them. Replace example IDs and placeholders with values from the current namespace. Structured command output defaults to TOON. Add "--format", "json" for JSON, or choose "yaml" or "human".`,
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "discover_abcli_commands",
		Description: "Search available angelbase API commands by intent, resource, or operation. Returns command syntax, supported arguments, request schemas, access requirements, and usage examples. Use this tool before executing unfamiliar commands.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"query": {
					"type": "string",
					"description": "What you want to accomplish on angelbase."
				}
			},
			"required": ["query"]
		}`),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: new(false)},
	}, func(_ context.Context, _ *mcp.CallToolRequest, input struct {
		Query string `json:"query"`
	}) (*mcp.CallToolResult, any, error) {
		result, err := abcli.DiscoverCommands(input.Query)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(result)}}}, nil, nil
	})
	if err := addSkillTool(server); err != nil {
		se.App.Logger().Error("MCP skills are unavailable", "error", err)
	}
	serverTool := func(name, description string, readOnly bool) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        name,
			Description: description,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: new(!readOnly)},
		}, func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			Args []string `json:"args" jsonschema:"One string per abcli argument, without the abcli executable. Example: [\"services\", \"list\", \"--per-page\", \"20\"]."`
		}) (*mcp.CallToolResult, any, error) {
			client, ok := ctx.Value(mcpClientContext{}).(*abcli.Client)
			if !ok {
				return nil, nil, errors.New("MCP API key is required")
			}
			result, err := abcli.Run(ctx, input.Args, client, abcli.Options{ReadOnly: readOnly, Format: abcli.FormatTOON})
			if err != nil {
				return nil, nil, err
			}
			if result.Format == abcli.FormatHuman {
				var text bytes.Buffer
				if err := abcli.Render(&text, result, abcli.FormatHuman, 120); err != nil {
					return nil, nil, errors.New("could not read the API response")
				}
				result = abcli.Result{Body: io.NopCloser(&text), ContentType: "text/plain; charset=utf-8"}
			}
			defer result.Body.Close()
			raw, err := io.ReadAll(io.LimitReader(result.Body, mcpOutputLimit+1))
			if err != nil {
				return nil, nil, errors.New("could not read the API response")
			}
			truncated := len(raw) > mcpOutputLimit
			text := strings.ToValidUTF8(string(raw[:min(len(raw), mcpOutputLimit)]), "\uFFFD")
			if strings.HasPrefix(result.ContentType, "image/") && !truncated {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{
					MIMEType: result.ContentType, Data: raw,
				}}}, nil, nil
			}
			if strings.HasPrefix(result.ContentType, "image/") || strings.HasPrefix(result.ContentType, "application/octet-stream") {
				text = result.ContentType + " (base64)\n" + base64.StdEncoding.EncodeToString(raw[:min(len(raw), mcpOutputLimit)])
			}
			if truncated {
				text += "\n[Output truncated at 64 KiB.]"
			}
			if text == "" {
				text = "Command succeeded with no response body."
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
		})
	}
	serverTool(abcli.MCPCommandTool, "Execute a documented angelbase API command with the caller's namespace API key. Use this tool for create, update, delete, and other operations unavailable through run_abcli_ro_command. Use discover_abcli_commands to check required arguments, flags, request schemas, and access before running an unfamiliar command. Pass the request body as one inline JSON argument after --data. Prefer run_abcli_ro_command for reads it supports.", false)
	serverTool(abcli.MCPReadCommandTool, "Retrieve data through the Angelbase CLI. This tool accepts GET commands at the Read access level. Prefer it for reads it supports. Use discover_abcli_commands to find and inspect unfamiliar commands before running them.", true)

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// The reverse proxy may reach this listener over loopback with the
		// public Host header. The route rejects browser origins and requires a key.
		DisableLocalhostProtection:   true,
		MaxRequestBodyBytes:          1 << 20,
		PropagateRequestCancellation: true,
	})
	serve := func(e *core.RequestEvent) error {
		if len(e.Request.Header.Values("Origin")) != 0 {
			return e.ForbiddenError("Browser origins are not supported by this endpoint.", nil)
		}
		token, _ := e.Get(mcpAPIKey).(string)
		if !isAPIKey(e.Auth) || token == "" {
			p.oauthChallenge(e, "mcp", "")
			return e.UnauthorizedError("An API key or OAuth access token is required.", nil)
		}
		local, ok := e.Request.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
		if !ok || local.Port <= 0 {
			return e.InternalServerError("Could not reach the local angelbase API.", nil)
		}
		origin := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(local.Port))
		client, err := abcli.NewClient(origin, token, e.Auth.GetString("namespace"), nil)
		if err != nil {
			return e.InternalServerError("Could not prepare the local angelbase API client.", nil)
		}
		ctx := context.WithValue(e.Request.Context(), mcpClientContext{}, client)
		handler.ServeHTTP(e.Response, e.Request.WithContext(ctx))
		return nil
	}
	r := newRoutes(se)
	r.GET(mcpPath, serve, globalRead())
	r.POST(mcpPath, serve, globalRead())
}

// addSkillTool registers load_skill. Its description lists every skill with its description,
// so an agent sees which skills exist without another call.
func addSkillTool(server *mcp.Server) error {
	all, err := skills.All()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(all))
	var description strings.Builder
	description.WriteString("Load an Angelbase skill: step-by-step instructions for a task, with the commands to run and the mistakes to avoid. When the user's request matches a skill below, load it before starting and follow it.\n\nSkills:")
	for _, skill := range all {
		names = append(names, skill.Name)
		description.WriteString("\n- " + skill.Name + ": " + skill.Description)
	}
	schema, err := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			// No enum: a client that cached this tool's schema can still load skills added later.
			"name": map[string]any{"type": "string", "description": "The skill to load, one of: " + strings.Join(names, ", ") + "."},
		},
		"required": []string{"name"},
	})
	if err != nil {
		return err
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "load_skill",
		Description: description.String(),
		InputSchema: json.RawMessage(schema),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: new(false)},
	}, func(_ context.Context, _ *mcp.CallToolRequest, input struct {
		Name string `json:"name"`
	}) (*mcp.CallToolResult, any, error) {
		skill, err := skills.Load(input.Name)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: skill.Content}}}, nil, nil
	})
	return nil
}
