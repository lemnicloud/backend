package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		client.WithForwardedOrigin(publicOrigin(e.Request))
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
		Name:        "angelbase",
		Title:       "angelbase",
		Description: "Deploy and manage apps and services on angelbase.",
		Version:     "0.1.0",
		WebsiteURL:  p.oauthIssuer,
		Icons: []mcp.Icon{
			{Source: p.oauthIssuer + "/icon-512x512.png", MIMEType: "image/png", Sizes: []string{"512x512"}},
			{Source: p.oauthIssuer + "/apple-touch-icon.png", MIMEType: "image/png", Sizes: []string{"180x180"}},
			{Source: p.oauthIssuer + "/favicon.svg", MIMEType: "image/svg+xml", Sizes: []string{"any"}},
		},
	}, &mcp.ServerOptions{
		Instructions: `angelbase runs abcli commands: abcli <noun> <verb> [name] [flags], such as service deploy web or env set web KEY=VALUE. Every resource is named by its name; IDs also work. When a task matches a skill listed in load_abcli_skill, load that skill first and follow it, and load the use-runtime-<name> skill of the service's runtime too. A skill already loaded stays valid; don't load it again. Look up an unfamiliar command with discover_abcli_commands: an empty query lists the nouns, a noun lists its commands, and an exact command such as service create returns its flags and examples. Run each command with the tool its discovery result names: run_abcli_read_command for reads, run_abcli_write_command for changes, run_abcli_delete_command for deletes. Pass one string per argument, without "abcli". Every input has a flag; don't build JSON. If the login reaches several namespaces, put "--namespace" and a slug at the front of the command's args, before the subcommand and any "--"; namespace list shows them. Output is TOON; add "--format", "json" for JSON. A command that follows work, such as service deploy or action run, returns after about 40 seconds if the work is still going, with finished false and the arguments to run next; run next again each time until the work ends. This is normal, not an error. Match the user. By default, assume they want only the result: choose names, regions, tiers, volume sizes, networks, and databases yourself from the skills' defaults, ask only what only they can decide, such as a site title, in one message, and report plainly: the URL, logins, and next steps. Once they show technical skill, such as naming a tier, volume, network, variable, branch, or command, be explicit for the rest of the conversation: say what you'll use before acting, ask before choices that cost money or are hard to change, and report exact names. Either way, get a yes before deleting data the user didn't ask to delete.`,
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "discover_abcli_commands",
		Description: "Look up abcli commands. An empty query lists the nouns, a noun such as service lists its commands, an exact command such as service create returns its arguments, flags, examples, and the run tool to use, and other text searches by intent. Use it before running an unfamiliar command.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"query": {
					"type": "string",
					"description": "A noun, an exact command, or what you want to do. Empty lists the nouns."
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
	runTool := func(name, level, description string) {
		readOnly := level == abcli.LevelRead
		mcp.AddTool(server, &mcp.Tool{
			Name:        name,
			Description: description,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: new(level == abcli.LevelDelete)},
		}, func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
			Args []string `json:"args" jsonschema:"One string per abcli argument, without abcli itself. Example: [\"service\", \"deploy\", \"web\"]."`
		}) (*mcp.CallToolResult, any, error) {
			client, ok := ctx.Value(mcpClientContext{}).(*abcli.Client)
			if !ok {
				return nil, nil, errors.New("MCP API key is required")
			}
			out, err := abcli.Run(ctx, input.Args, client, abcli.Options{Level: level, Format: abcli.FormatTOON, MaxWait: mcpMaxWait})
			if err != nil {
				return nil, nil, err
			}
			text := strings.ToValidUTF8(out, "\uFFFD")
			if len(text) > mcpOutputLimit {
				text = text[:mcpOutputLimit] + "\n[Output truncated at 64 KiB.]"
			}
			if strings.TrimSpace(text) == "" {
				text = "Done."
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
		})
	}
	runTool(abcli.MCPReadTool, abcli.LevelRead, "Run an abcli command that only reads, such as service list, service logs web, or action list blog. Discovery names the tool for each command.")
	runTool(abcli.MCPWriteTool, abcli.LevelWrite, "Run an abcli command that creates or changes something, such as service create, service deploy, env set, or action run. Deletes use run_abcli_delete_command.")
	runTool(abcli.MCPDeleteTool, abcli.LevelDelete, "Run an abcli command that deletes or removes something, such as service delete, volume delete, or member remove. Confirm with the user first; pass --yes.")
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
