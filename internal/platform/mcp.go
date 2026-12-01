package platform

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	"angelcloud/backend/internal/abcli"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpPath = "/mcp"
const mcpAPIKey = "angelbaseMCPAPIKey"
const mcpOutputLimit = 64 << 10

type mcpClientContext struct{}

func bindMCP(se *core.ServeEvent) {
	server := mcp.NewServer(&mcp.Implementation{Name: "angelbase", Version: "1.0.0"}, &mcp.ServerOptions{
		Instructions: `Use the abcli tools with an array of arguments. Call run_abcli_ro_command with ["help"] to discover read commands. Use run_abcli_command with ["help"] for all commands. For details, pass a resource, an action, and "--help". Results are JSON; add "--format", "toon" for a compact form, or "yaml" or "human".`,
	})
	serverTool := func(name, description string, readOnly bool) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        name,
			Description: description,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: new(!readOnly)},
		}, func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			Args []string `json:"args" jsonschema:"abcli arguments without the abcli executable"`
		}) (*mcp.CallToolResult, any, error) {
			client, ok := ctx.Value(mcpClientContext{}).(*abcli.Client)
			if !ok {
				return nil, nil, errors.New("MCP API key is required")
			}
			result, err := abcli.Run(ctx, input.Args, client, abcli.Options{ReadOnly: readOnly})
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
	serverTool("run_abcli_command", "Run one documented angelbase API command with the caller's namespace API key. Use inline JSON for --data. Use [\"help\"] to list resources.", false)
	serverTool("run_abcli_ro_command", "Run one abcli GET command at the Read access level. Use [\"help\"] to list resources.", true)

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
			e.Response.Header().Set("WWW-Authenticate", `Bearer realm="angelbase"`)
			return e.UnauthorizedError("A namespace API key is required.", nil)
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
