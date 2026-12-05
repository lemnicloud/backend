package platform

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"angelcloud/backend/internal/abcli"
	"angelcloud/backend/internal/skills"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpPath = "/mcp"
const mcpDocsPath = "/docs/mcp/"
const mcpAPIKey = "angelbaseMCPAPIKey"
const mcpOutputLimit = 64 << 10

// mcpMaxWait caps services deploy --wait. Tool hosts often end a call after about a minute,
// and the deploy request itself takes some of that.
const mcpMaxWait = 40 * time.Second

type mcpClientContext struct{}

func (p *Platform) bindMCP(se *core.ServeEvent) {
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return p.newMCPServer() }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// The reverse proxy may reach this listener over loopback with the
		// public Host header. The route rejects browser origins and requires a key.
		DisableLocalhostProtection:   true,
		MaxRequestBodyBytes:          1 << 20,
		PropagateRequestCancellation: true,
	})
	// Run before oauthResource and RequireAuth, so a browser opening /mcp
	// is sent to the docs instead of a raw 401 JSON body.
	se.Router.Bind(&hook.Handler[*core.RequestEvent]{
		Id:       "mcpDocsRedirect",
		Priority: apis.DefaultLoadAuthTokenMiddlewarePriority - 3,
		Func: func(e *core.RequestEvent) error {
			if e.Request.URL.Path == mcpPath && mcpWantsDocs(e.Request) {
				return e.Redirect(http.StatusFound, mcpDocsPath)
			}
			return e.Next()
		},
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

func (p *Platform) newMCPServer() *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:       "angelbase",
		Version:    "0.1.0",
		WebsiteURL: p.oauthIssuer,
		Icons: []mcp.Icon{
			{Source: p.oauthIssuer + "/apple-touch-icon.png", MIMEType: "image/png", Sizes: []string{"180x180"}},
			{Source: p.oauthIssuer + "/favicon.svg", MIMEType: "image/svg+xml", Sizes: []string{"any"}},
		},
	}, &mcp.ServerOptions{
		Instructions: `When a task matches a skill listed in load_abcli_skill, load that skill first and follow it. If load_abcli_skill lists a use-runtime-<name> skill for the runtime you are using, load it as well. A skill already loaded in this conversation stays valid: reuse it instead of loading it again, even when another skill refers to it. Use discover_abcli_commands before executing an unfamiliar command. Pass an intent, a resource name, or an exact command name as query. An empty query lists resources. If a search result gives start_args, replace placeholders and use the indicated read tool directly for its defaults. Otherwise look up the exact command name for syntax, then follow the tool and access level in the result. Pass one string per argument, without the abcli executable. If the API key reaches several namespaces, add "--namespace" and a namespace slug or ID; "namespaces list" shows them. Replace example IDs and placeholders with values from the current namespace. Structured command output defaults to TOON. Add "--format", "json" for JSON, or choose "yaml" or "human".`,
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
	if err := p.addSkillTool(server); err != nil {
		p.app.Logger().Error("MCP skills are unavailable", "error", err)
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
			result, err := abcli.Run(ctx, input.Args, client, abcli.Options{ReadOnly: readOnly, Format: abcli.FormatTOON, MaxWait: mcpMaxWait})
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
	serverTool(abcli.MCPReadCommandTool, "Retrieve data through the Angelbase CLI. This tool runs every command that changes nothing, including reads that need a Write key, such as service operations. Prefer it for reads. Use discover_abcli_commands to find and inspect unfamiliar commands before running them.", true)
	return server

}

// addSkillTool registers load_abcli_skill. Its description lists every skill with its description,
// so an agent sees which skills exist without another call. Built-in skills ship in the
// binary; runtime skills come from a non-empty runtimes.skill field as use-runtime-<name>.
func (p *Platform) addSkillTool(server *mcp.Server) error {
	all, err := p.mcpSkills()
	if err != nil {
		return err
	}
	var description strings.Builder
	description.WriteString("Load the skill matching a task before starting it. Also load use-runtime-<name> for the service's runtime.\n\nSkills:")
	for _, skill := range all {
		description.WriteString("\n- " + skill.Name + ": " + skill.Description)
	}
	schema, err := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			// No enum: a client that cached this tool's schema can still load skills added later.
			"name": map[string]any{"type": "string", "description": "A skill name listed above."},
		},
		"required": []string{"name"},
	})
	if err != nil {
		return err
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "load_abcli_skill",
		Description: description.String(),
		InputSchema: json.RawMessage(schema),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: new(false)},
	}, func(_ context.Context, _ *mcp.CallToolRequest, input struct {
		Name string `json:"name"`
	}) (*mcp.CallToolResult, any, error) {
		skill, err := p.loadMCPSkill(input.Name)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: skill.Content}}}, nil, nil
	})
	return nil
}

func (p *Platform) mcpSkills() ([]skills.Skill, error) {
	all, err := skills.All()
	if err != nil {
		return nil, err
	}
	runtimeSkills, err := p.runtimeSkills()
	if err != nil {
		return nil, err
	}
	out := append(append([]skills.Skill{}, all...), runtimeSkills...)
	slices.SortFunc(out, func(a, b skills.Skill) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (p *Platform) runtimeSkills() ([]skills.Skill, error) {
	if p.app == nil {
		return nil, nil
	}
	records, err := p.app.FindAllRecords("runtimes")
	if err != nil {
		return nil, err
	}
	var out []skills.Skill
	for _, record := range records {
		skill, ok, err := runtimeSkillFromRecord(record)
		if err != nil {
			p.app.Logger().Warn("runtime skill is invalid", "runtime", record.GetString("name"), "error", err)
			continue
		}
		if ok {
			out = append(out, skill)
		}
	}
	return out, nil
}

func runtimeSkillFromRecord(r *core.Record) (skills.Skill, bool, error) {
	raw := strings.TrimSpace(r.GetString("skill"))
	if raw == "" {
		return skills.Skill{}, false, nil
	}
	skill, err := skills.ParseRuntimeSkill(r.GetString("name"), raw)
	if err != nil {
		return skills.Skill{}, false, err
	}
	return skill, true, nil
}

func (p *Platform) loadMCPSkill(name string) (skills.Skill, error) {
	all, err := p.mcpSkills()
	if err != nil {
		return skills.Skill{}, err
	}
	for _, skill := range all {
		if skill.Name == name {
			return skill, nil
		}
	}
	names := make([]string, 0, len(all))
	for _, skill := range all {
		names = append(names, skill.Name)
	}
	return skills.Skill{}, fmt.Errorf("unknown skill %q. Available skills: %s", name, strings.Join(names, ", "))
}

// mcpWantsDocs reports an unauthenticated GET from a browser opening /mcp,
// as opposed to an MCP client probing the endpoint.
func mcpWantsDocs(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if r.Header.Get("Authorization") != "" {
		return false
	}
	if len(r.Header.Values("Origin")) != 0 {
		return false
	}
	if r.Header.Get("Mcp-Session-Id") != "" || r.Header.Get("MCP-Protocol-Version") != "" {
		return false
	}
	return acceptPrefersHTML(r.Header.Get("Accept"))
}

// acceptPrefersHTML reports that Accept explicitly names HTML and does not
// also name an MCP response type. A wildcard such as */* does not count.
func acceptPrefersHTML(header string) bool {
	if acceptTypeQuality(header, "text/html") == 0 && acceptTypeQuality(header, "application/xhtml+xml") == 0 {
		return false
	}
	return acceptTypeQuality(header, "application/json") == 0 && acceptTypeQuality(header, "text/event-stream") == 0
}

func acceptTypeQuality(header, typ string) float64 {
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(part, ";")
		if strings.ToLower(strings.TrimSpace(fields[0])) != typ {
			continue
		}
		q := 1.0
		for _, param := range fields[1:] {
			key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
			if !ok || !strings.EqualFold(key, "q") {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.Trim(value, `"`), 64)
			if err != nil || parsed < 0 {
				return 0
			}
			if parsed > 1 {
				parsed = 1
			}
			q = parsed
		}
		return q
	}
	return 0
}

// AcceptQuality is the q value an Accept header gives a media type it names exactly, or 0.
// Wildcards such as */* do not count.
func AcceptQuality(header, typ string) float64 {
	return acceptTypeQuality(header, typ)
}
