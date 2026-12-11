package abcli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

var serviceArg = arg{Name: "service", Help: "Service name."}

// serviceFlags set a service's settings on create and update.
var serviceFlags = []flag{
	{Name: "type", Kind: kindString, Help: "web (public), private (private network only), or worker (no port)."},
	{Name: "tier", Kind: kindString, Help: "Tier name, such as x1. abcli tier list shows them."},
	{Name: "region", Kind: kindString, Help: "Region the tier is in, such as sgp1. Needed only when several regions have a tier of that name. abcli region list shows them."},
	{Name: "repo", Kind: kindString, Help: "Git repository URL to deploy from. Passing it switches a GitHub service back to Git."},
	{Name: "ref", Kind: kindString, Help: "Git branch, tag, or commit to deploy."},
	{Name: "root-dir", Kind: kindString, Help: "Directory in the repository to build and run from."},
	{Name: "git-secret", Kind: kindString, Help: "Name of the secret that holds Git credentials for a private repository."},
	{Name: "github-repo", Kind: kindString, Help: "GitHub repository as owner/name or numeric ID. Uses the namespace's GitHub App connection and implies GitHub. abcli github repositories shows them."},
	{Name: "auto-deploy", Kind: kindBool, Help: "Deploy when a commit is pushed to a GitHub repository. On by default for GitHub services."},
	{Name: "source-file", Kind: kindString, Help: "Local file to use as the source of a Code editor service (terminal only)."},
	{Name: "source-code", Kind: kindString, Help: "Source of a Code editor service, inline."},
	{Name: "source-filename", Kind: kindString, Help: "File name of a Code editor service's source, such as main.go."},
	{Name: "start", Kind: kindString, Help: "Command that starts the service."},
	{Name: "build", Kind: kindString, Help: "Build script, run after checkout."},
	{Name: "port", Kind: kindInt, Help: "Port a web or private service listens on."},
	{Name: "cells", Kind: kindInt, Help: "Number of cells to run."},
	{Name: "compiled", Kind: kindBool, Help: "Ship only the build's binary."},
	{Name: "binary", Kind: kindString, Help: "Path of the binary the build makes, with --compiled."},
	{Name: "network", Kind: kindString, Help: "Name of the private network to join. Empty leaves it."},
	{Name: "ondemand", Kind: kindBool, Help: "Sleep when idle and wake on the next request."},
	{Name: "stay-current", Kind: kindBool, Help: "Redeploy automatically when the runtime is upgraded."},
	{Name: "edge-config", Kind: kindStrings, Help: "Edge configuration ID. Repeat for more; given at all, replaces the list."},
	{Name: "no-additional-ports", Kind: kindBool, Help: "Remove every additional port."},
	{Name: "data", Kind: kindString, Help: "Request body as JSON, for scripts. Flags override its fields."},
}

func init() {
	for n := 1; n <= 9; n++ {
		serviceFlags = append(serviceFlags,
			flag{Name: fmt.Sprintf("additional-port-%d", n), Kind: kindString, Help: fmt.Sprintf("Additional port in slot %d, as PORT or PORT:LABEL. The app gets ADDITIONAL_PORT_%d.", n, n)},
			flag{Name: fmt.Sprintf("no-additional-port-%d", n), Kind: kindBool, Help: fmt.Sprintf("Remove additional port slot %d.", n)},
		)
	}

	addNoun(noun{Name: "service", Short: "Create, deploy, and run services", Group: "services"})
	addNoun(noun{Name: "source", Short: "Read and edit a Code editor service's source", Group: "services"})

	addCommand(&command{
		Noun: "service", Verb: "list", Short: "List services with their state and URL",
		Examples: []string{"service list"},
		Run: func(x *ctx) error {
			q := url.Values{"perPage": {"500"}}
			ns, err := x.listNamespace()
			if err != nil {
				return err
			}
			if ns != "" {
				q.Set("namespace", ns)
			}
			raw, err := x.get("/api/collections/services/records", q)
			if err != nil {
				return err
			}
			return x.print(sortItems(raw, "name", false), view{Columns: []string{"name", "type", "desired_state", "runtime_name", "region_name", "tier_name", "cell_count", "url"}})
		},
	})
	addCommand(&command{
		Noun: "service", Verb: "show", Short: "Show a service's settings, state, release, and health",
		Long:     "Show a service's settings, state, URL, current release, and a health check of a running web service.",
		Args:     []arg{serviceArg},
		Flags:    []flag{{Name: "no-check", Kind: kindBool, Help: "Skip the health check."}},
		Examples: []string{"service show web"},
		Intents:  []string{"status", "url", "health", "is it up"},
		Run:      serviceShow,
	})
	addCommand(&command{
		Noun: "service", Verb: "create", Short: "Create a service", Level: LevelWrite,
		Long: "Create a service from a Git repository, Code editor source, or an application runtime such as wordpress. " +
			"The start command, build script, and port default to the runtime's own. Deploy it afterwards with abcli service deploy.",
		Args: []arg{{Name: "name", Help: "Service name: lowercase letters, digits, and hyphens. Part of its URL."}},
		Flags: append([]flag{
			{Name: "runtime", Kind: kindString, Help: "Runtime slug, such as node-24 or wordpress. abcli runtime list shows them.", Required: true},
			{Name: "stopped", Kind: kindBool, Help: "Create it stopped."},
			{Name: "env", Kind: kindStrings, Help: "KEY=VALUE variable to start with. Repeat for more. The runtime's required variables start at their defaults."},
			{Name: "secret", Kind: kindStrings, Help: "KEY from --env to store as a secret. Repeat for more."},
		}, serviceFlags...),
		Examples: []string{
			"service create web --runtime node-24 --tier x1 --repo https://github.com/acme/web",
			"service create web --runtime node-24 --tier x1 --github-repo acme/web",
			"service create blog --runtime wordpress --tier x1",
			"service create hello --runtime go --tier x1 --source-filename main.go --source-code 'package main ...'",
		},
		Run: serviceCreate,
	})
	addCommand(&command{
		Noun: "service", Verb: "update", Short: "Change a service's settings", Level: LevelWrite,
		Long: "Change a service's settings. Only the flags you pass change. Deploy afterwards for settings that take effect on deploy; " +
			"a runtime change builds the service on the new runtime.",
		Args: []arg{serviceArg},
		Flags: append([]flag{
			{Name: "runtime", Kind: kindString, Help: "Runtime slug to move the service to, such as bun. abcli runtime list shows them."},
		}, serviceFlags...),
		Examples: []string{"service update web --tier x2", "service update web --runtime bun", "service update web --github-repo acme/other", "service update web --additional-port-1 8443:admin", "service update web --start 'node server.js'"},
		Run:      serviceUpdate,
	})
	addCommand(&command{
		Noun: "service", Verb: "delete", Short: "Delete a service", Level: LevelDelete,
		Args:     []arg{serviceArg},
		Flags:    []flag{yesFlag},
		Examples: []string{"service delete web --yes"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			if err := x.confirm(fmt.Sprintf("Delete service %s? Its releases and cells go with it.", x.arg(0))); err != nil {
				return err
			}
			if _, err := x.call(http.MethodDelete, "/api/collections/services/records/"+pathID(id), nil, nil); err != nil {
				return err
			}
			return x.printValue(map[string]any{"deleted": x.arg(0)}, view{Done: "Deleted " + x.arg(0) + "."})
		},
	})
	addCommand(&command{
		Noun: "service", Verb: "deploy", Short: "Deploy a service and follow it until it finishes", Level: LevelWrite,
		Long: "Deploy a service: check out its repository, build, and roll its cells. abcli follows the deployment until it " +
			"succeeds or fails; Ctrl-C stops following, not the deployment. Under MCP it follows for up to 40 seconds; if the " +
			"deployment is still going, it returns finished false and next, the arguments that keep following it.",
		Args: []arg{serviceArg},
		Flags: []flag{
			{Name: "ref", Kind: kindString, Help: "Deploy this branch, tag, or commit instead of the configured ref."},
			detachFlag,
		},
		Examples: []string{"service deploy web", "service deploy web --ref v1.2.0", "service deploy web --detach"},
		Intents:  []string{"ship", "release", "redeploy", "roll out", "push"},
		Run:      serviceDeploy,
	})
	for _, state := range []struct{ verb, value, short string }{
		{"start", "running", "Start a stopped service"},
		{"stop", "stopped", "Stop a service's cells"},
	} {
		state := state
		addCommand(&command{
			Noun: "service", Verb: state.verb, Short: state.short, Level: LevelWrite,
			Args:     []arg{serviceArg},
			Examples: []string{"service " + state.verb + " web"},
			Run: func(x *ctx) error {
				return x.patchService(x.arg(0), map[string]any{"desired_state": state.value}, "Service "+x.arg(0)+" is now "+state.value+".")
			},
		})
	}
	addCommand(&command{
		Noun: "service", Verb: "scale", Short: "Set how many cells a service runs", Level: LevelWrite,
		Args:     []arg{serviceArg, {Name: "cells", Help: "Number of cells."}},
		Examples: []string{"service scale web 2"},
		Intents:  []string{"replicas", "instances"},
		Run: func(x *ctx) error {
			n, err := strconv.Atoi(x.arg(1))
			if err != nil || n < 0 {
				return usage("cells must be a whole number")
			}
			return x.patchService(x.arg(0), map[string]any{"cell_count": n}, fmt.Sprintf("Service %s now runs %d %s.", x.arg(0), n, plural(int64(n), "cell", "cells")))
		},
	})
	addCommand(&command{
		Noun: "service", Verb: "logs", Short: "Show a service's logs",
		Long: "Show a service's recent app and HTTP logs, newest last. -f keeps printing new lines (terminal only).",
		Args: []arg{serviceArg},
		Flags: []flag{
			{Name: "follow", Short: "f", Kind: kindBool, Help: "Keep printing new lines."},
			{Name: "since", Kind: kindString, Help: "How far back to look, such as 15m or 2h."},
			{Name: "from", Kind: kindString, Help: "Start of a time range, RFC 3339."},
			{Name: "to", Kind: kindString, Help: "End of a time range, RFC 3339."},
			{Name: "cursor", Kind: kindString, Help: "Older page cursor from a previous result."},
			{Name: "source", Kind: kindString, Help: "Comma-separated app, http, and build."},
			{Name: "http", Kind: kindBool, Help: "Only HTTP request logs."},
			{Name: "build", Kind: kindBool, Help: "Only build logs."},
			{Name: "status", Kind: kindString, Help: "HTTP status or class, such as 502 or 5xx."},
			{Name: "contains", Kind: kindString, Help: "Only lines containing this text."},
			{Name: "limit", Kind: kindInt, Default: "50", Help: "Most lines to show (up to 50)."},
			{Name: "release", Kind: kindString, Help: "Only lines from this release, such as v12. Not for HTTP logs."},
			{Name: "counts", Kind: kindBool, Help: "Count matching lines over time instead of listing them, to find a spike."},
			{Name: "step", Kind: kindString, Help: "Bucket size with --counts, such as 5m."},
		},
		Examples: []string{"service logs web", "service logs web -f", "service logs web --http --status 5xx --since 1h", "service logs web --counts --status 5xx --since 6h"},
		Intents:  []string{"errors", "crash", "502", "debug"},
		Run:      serviceLogs,
	})
	addCommand(&command{
		Noun: "service", Verb: "observe", Short: "Summarize a service's health: state, errors, latency, CPU, memory, and last deploy",
		Long: "Summarize a service's recent health in one call: its state, HTTP errors and latency, app error lines, CPU and " +
			"memory, and its last deployment. Start an investigation here, then drill down with service logs or service metrics.",
		Args:     []arg{serviceArg},
		Flags:    timeFlags,
		Examples: []string{"service observe web", "service observe web --since 6h"},
		Intents:  []string{"slow", "unhealthy", "crashing", "502", "503", "5xx", "after deploy", "regression", "investigate"},
		Run: func(x *ctx) error {
			return x.observe("observe", x.timeQuery(url.Values{}))
		},
	})
	addCommand(&command{
		Noun: "service", Verb: "metrics", Short: "Show a service's CPU and memory",
		Args: []arg{serviceArg},
		Flags: append([]flag{
			{Name: "per-cell", Kind: kindBool, Help: "A series per cell instead of the whole service."},
			{Name: "step", Kind: kindString, Help: "Sampling step, such as 1m."},
			{Name: "metric", Kind: kindString, Help: "cpu or memory. Both when left out."},
		}, timeFlags...),
		Examples: []string{"service metrics web --since 6h", "service metrics web --per-cell"},
		Intents:  []string{"cpu", "memory", "usage"},
		Run: func(x *ctx) error {
			q := x.timeQuery(url.Values{})
			if v := x.str("step"); v != "" {
				q.Set("step", v)
			}
			if v := x.str("metric"); v != "" {
				q.Set("metrics", v)
			}
			if x.on("per-cell") {
				q.Set("group_by", "cell")
			}
			return x.observe("metrics", q)
		},
	})
	addCommand(&command{
		Noun: "service", Verb: "check", Short: "Send one request to a web service and show the response",
		Args:     []arg{serviceArg},
		Flags:    []flag{{Name: "path", Kind: kindString, Default: "/", Help: "Path to request, such as /health."}},
		Examples: []string{"service check web", "service check web --path /health"},
		Intents:  []string{"probe", "health", "up", "responding"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/services/"+pathID(id)+"/probe", url.Values{"path": {x.str("path")}})
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "service", Verb: "branch", Short: "Create a branch service from another service", Level: LevelWrite,
		Args: []arg{serviceArg, {Name: "name", Help: "The branch's name. It starts with the service's name and a hyphen."}},
		Flags: []flag{
			{Name: "ref", Kind: kindString, Help: "Git ref the branch deploys."},
			{Name: "tier", Kind: kindString, Help: "Tier name. Defaults to the service's tier."},
			{Name: "region", Kind: kindString, Help: "Region of --tier. Defaults to the service's region."},
			{Name: "join-network", Kind: kindBool, Help: "Join the service's private network."},
			{Name: "env", Kind: kindStrings, Help: "KEY=VALUE variable for the branch. Repeat for more; given at all, replaces the copied variables."},
		},
		Examples: []string{"service branch web web-preview --ref feature/login"},
		Run:      serviceBranch,
	})
	addCommand(&command{
		Noun: "service", Verb: "clear-cache", Short: "Clear a service's build cache", Level: LevelWrite,
		Args:     []arg{serviceArg},
		Examples: []string{"service clear-cache web"},
		Run: func(x *ctx) error {
			return x.servicePost(x.arg(0), "/build-cache/clear", "Cleared the build cache of "+x.arg(0)+".")
		},
	})
	addCommand(&command{
		Noun: "service", Verb: "reset-repo", Short: "Reset the platform's copy of a service's repository", Level: LevelWrite,
		Args:     []arg{serviceArg},
		Flags:    []flag{yesFlag},
		Examples: []string{"service reset-repo web --yes"},
		Run: func(x *ctx) error {
			if err := x.confirm("Reset the repository copy of " + x.arg(0) + "? The next deploy clones it again."); err != nil {
				return err
			}
			return x.servicePost(x.arg(0), "/repo/reset", "Reset the repository copy of "+x.arg(0)+".")
		},
	})
	addCommand(&command{
		Noun: "service", Verb: "traffic", Short: "Show a service's traffic protection settings",
		Args:     []arg{serviceArg},
		Examples: []string{"service traffic web"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/services/"+pathID(id)+"/traffic-configs", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})

	addCommand(&command{
		Noun: "source", Verb: "show", Short: "Show a Code editor service's source",
		Args: []arg{serviceArg},
		Flags: []flag{
			{Name: "start-line", Kind: kindInt, Help: "First line to show."},
			{Name: "limit", Kind: kindInt, Help: "Most lines to show (up to 500)."},
		},
		Examples: []string{"source show hello", "source show hello --start-line 40 --limit 20"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			q := url.Values{}
			if x.changed("start-line") {
				q.Set("start_line", itoa(x.num("start-line")))
			}
			if x.changed("limit") {
				q.Set("limit", itoa(x.num("limit")))
			}
			raw, err := x.get("/api/services/"+pathID(id)+"/source", q)
			if err != nil {
				return err
			}
			return x.printSource(raw)
		},
	})
	addCommand(&command{
		Noun: "source", Verb: "deployed", Short: "Show the source the running release was built from",
		Long:     "Show the Code editor source the service's running release was built from, which can differ from the saved source until you deploy.",
		Args:     []arg{serviceArg},
		Examples: []string{"source deployed hello"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/services/"+pathID(id)+"/deployed-source", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "source", Verb: "grep", Short: "Search a Code editor service's source",
		Args: []arg{serviceArg, {Name: "pattern", Help: "Regular expression (RE2)."}},
		Flags: []flag{
			{Name: "ignore-case", Short: "i", Kind: kindBool, Help: "Match without regard to case."},
			{Name: "context", Short: "C", Kind: kindInt, Help: "Lines of context around each match."},
			{Name: "limit", Kind: kindInt, Help: "Most matching lines."},
		},
		Examples: []string{"source grep hello 'func main'", "source grep hello todo -i -C 2"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			body := map[string]any{"pattern": x.arg(1)}
			x.set(body, map[string]string{"ignore-case": "ignore_case", "context": "context", "limit": "limit"})
			raw, err := x.call(http.MethodPost, "/api/services/"+pathID(id)+"/source/search", nil, body)
			if err != nil {
				return err
			}
			return x.printSource(raw)
		},
	})
	addCommand(&command{
		Noun: "source", Verb: "replace", Short: "Replace text in a Code editor service's source", Level: LevelWrite,
		Long: "Replace text that occurs exactly once in a Code editor service's source. Pass the revision from source show or " +
			"source grep, so a change made meanwhile isn't overwritten. Deploy afterwards.",
		Args: []arg{serviceArg},
		Flags: []flag{
			{Name: "old", Kind: kindString, Help: "Exact text to replace. It must occur once.", Required: true},
			{Name: "new", Kind: kindString, Help: "Replacement text. Empty deletes the text."},
			{Name: "revision", Kind: kindString, Help: "Revision from source show or source grep.", Required: true},
		},
		Examples: []string{"source replace hello --revision abc123 --old 'Hello' --new 'Hello, world'"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			if x.str("old") == "" || x.str("revision") == "" {
				return usage("--old and --revision are required")
			}
			body := map[string]any{"old_string": x.str("old"), "new_string": x.str("new"), "revision": x.str("revision")}
			raw, err := x.call(http.MethodPatch, "/api/services/"+pathID(id)+"/source", nil, body)
			if err != nil {
				return err
			}
			x.note("Saved. Deploy it with: abcli service deploy %s", x.arg(0))
			return x.print(raw, view{})
		},
	})
}

func (x *ctx) patchService(ref string, body map[string]any, done string) error {
	id, err := x.resolve("service", ref)
	if err != nil {
		return err
	}
	raw, err := x.call(http.MethodPatch, "/api/collections/services/records/"+pathID(id), nil, body)
	if err != nil {
		return err
	}
	return x.print(raw, view{Done: done})
}

func (x *ctx) servicePost(ref, suffix, done string) error {
	id, err := x.resolve("service", ref)
	if err != nil {
		return err
	}
	raw, err := x.call(http.MethodPost, "/api/services/"+pathID(id)+suffix, nil, map[string]any{})
	if err != nil {
		return err
	}
	return x.print(raw, view{Done: done})
}

func serviceShow(x *ctx) error {
	id, err := x.resolve("service", x.arg(0))
	if err != nil {
		return err
	}
	raw, err := x.get("/api/collections/services/records/"+pathID(id), nil)
	if err != nil {
		return err
	}
	var svc map[string]any
	if err := decode(raw, &svc); err != nil {
		return err
	}
	delete(svc, "source_code")
	if rel, _ := svc["release"].(string); rel != "" {
		if r, err := x.get("/api/collections/releases/records/"+pathID(rel), url.Values{"fields": {"version,status,commit_sha,ref"}}); err == nil {
			var release map[string]any
			if json.Unmarshal(r, &release) == nil {
				svc["release_version"] = release["version"]
			}
		}
	}
	if !x.on("no-check") && svc["type"] == "web" && svc["desired_state"] == "running" {
		if probe, err := x.get("/api/services/"+pathID(id)+"/probe", url.Values{"path": {"/"}}); err == nil {
			var p map[string]any
			if json.Unmarshal(probe, &p) == nil {
				health := map[string]any{}
				for _, k := range []string{"status", "duration_ms", "error"} {
					if v, ok := p[k]; ok {
						health[k] = v
					}
				}
				svc["health"] = health
			}
		} else {
			svc["health"] = map[string]any{"skipped": "checked moments ago; run abcli service check later"}
		}
	}
	return x.printValue(svc, view{})
}

// platformModel is a runtime and tier catalog entry from /api/platform/models.
type platformModel struct {
	ID       string
	Name     string
	Pool     string
	Region   struct{ ID, Name string }
	Tiers    []struct{ ID, Name string }
	Runtimes []struct {
		ID, Name, Slug           string
		Application, CompiledDef bool
	}
}

func (x *ctx) models() ([]platformModel, error) {
	raw, err := x.get("/api/platform/models", nil)
	if err != nil {
		return nil, err
	}
	var models []platformModel
	if err := json.Unmarshal(raw, &models); err != nil {
		var wrapped struct{ Items []platformModel }
		if json.Unmarshal(raw, &wrapped) != nil {
			return nil, errors.New("could not read the platform's models")
		}
		models = wrapped.Items
	}
	return models, nil
}

// runtimeAndTier finds a runtime by slug and a tier by name in the same model. Tier names are
// unique within a region, so region (a name or ID) picks between regions that share one; empty
// accepts any region as long as only one has the tier.
func (x *ctx) runtimeAndTier(runtime, tier, region string) (runtimeID, tierID string, err error) {
	models, err := x.models()
	if err != nil {
		return "", "", err
	}
	var tiers []string
	type match struct{ runtime, tier, region string }
	var matches []match
	for _, m := range models {
		if region != "" && !strings.EqualFold(m.Region.Name, region) && m.Region.ID != region {
			continue
		}
		var rt string
		for _, r := range m.Runtimes {
			if r.Slug == runtime || r.ID == runtime || r.Name == runtime {
				rt = r.ID
			}
		}
		if rt == "" {
			continue
		}
		for _, t := range m.Tiers {
			if tier == "" {
				tiers = append(tiers, t.Name)
				continue
			}
			if t.Name == tier || t.ID == tier {
				matches = append(matches, match{rt, t.ID, m.Region.Name})
			}
			tiers = append(tiers, t.Name)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0].runtime, matches[0].tier, nil
	case 0:
	default:
		var regions []string
		for _, m := range matches {
			regions = append(regions, m.region)
		}
		return "", "", usage("several regions have tier %q: %s. Pass --region", tier, strings.Join(uniqueStrings(regions), ", "))
	}
	if len(tiers) == 0 {
		if region != "" {
			return "", "", usage("no runtime %q in region %q. abcli runtime show %s lists its regions", runtime, region, runtime)
		}
		return "", "", usage("no runtime %q. abcli runtime list shows them", runtime)
	}
	if tier == "" {
		return "", "", usage("--tier is required. Tiers for %s: %s", runtime, strings.Join(uniqueStrings(tiers), ", "))
	}
	return "", "", usage("no tier %q for %s. Tiers: %s", tier, runtime, strings.Join(uniqueStrings(tiers), ", "))
}

// tierID finds a tier by name in the model of the service's runtime, in region (empty: any
// region that alone has the tier).
func (x *ctx) tierID(runtimeID, tier, region string) (string, error) {
	_, id, err := x.runtimeAndTier(runtimeID, tier, region)
	return id, err
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// serviceBody builds a service create or update body from --data and the flags.
func (x *ctx) serviceBody(runtimeID string, current map[string]any) (map[string]any, error) {
	body := map[string]any{}
	if data := x.str("data"); data != "" {
		if err := json.Unmarshal([]byte(data), &body); err != nil {
			return nil, usage("--data must be a JSON object: %s", err)
		}
	}
	x.set(body, map[string]string{
		"type": "type", "repo": "repo_url", "ref": "ref", "root-dir": "root_dir",
		"source-code": "source_code", "source-filename": "source_filename", "start": "entrypoint",
		"build": "build_script", "port": "port", "cells": "cell_count", "compiled": "compiled",
		"binary": "target_binary", "ondemand": "ondemand", "stay-current": "stay_current",
	})
	provider := ""
	if current != nil {
		provider, _ = current["git_provider"].(string)
		if provider == "" {
			provider = "git"
		}
	}
	if value, ok := body["git_provider"].(string); ok && value != "" {
		provider = value
	}
	if x.changed("github-repo") {
		if x.changed("repo") {
			return nil, usage("--repo and --github-repo can't be used together. Use --github-repo for a GitHub repository")
		}
		if x.changed("git-secret") {
			return nil, usage("GitHub services use the App connection; don't pass --git-secret")
		}
		selection, err := x.githubRepository(x.str("github-repo"))
		if err != nil {
			return nil, err
		}
		body["git_provider"] = "github"
		body["git_installation"] = selection.Installation
		body["git_repo_id"] = selection.ID
		provider = "github"
	} else if x.changed("repo") {
		body["git_provider"] = "git"
		provider = "git"
	}
	if provider == "github" && x.changed("git-secret") {
		return nil, usage("GitHub services use the App connection; don't pass --git-secret")
	}
	if x.changed("auto-deploy") {
		if provider != "github" {
			return nil, usage("--auto-deploy is only for GitHub services; pass --github-repo")
		}
		body["auto_deploy"] = x.on("auto-deploy")
	}
	if path := x.str("source-file"); path != "" {
		if x.hosted {
			return nil, usage("--source-file reads a local file; pass --source-code and --source-filename instead")
		}
		code, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		body["source_code"] = string(code)
		if _, ok := body["source_filename"]; !ok {
			body["source_filename"] = filepath.Base(path)
		}
	}
	if x.changed("git-secret") {
		body["git_secret"] = ""
		if ref := x.str("git-secret"); ref != "" {
			id, err := x.resolve("secret", ref)
			if err != nil {
				return nil, err
			}
			body["git_secret"] = id
		}
	}
	if x.changed("network") {
		body["network"] = ""
		if ref := x.str("network"); ref != "" {
			id, err := x.resolve("network", ref)
			if err != nil {
				return nil, err
			}
			body["network"] = id
		}
	}
	if x.changed("runtime") && current != nil {
		// The tier and its defaults follow the new runtime, not the one it runs on now.
		raw, err := x.get("/api/platform/runtimes", url.Values{"runtime": {x.str("runtime")}})
		if err != nil {
			return nil, err
		}
		var details struct{ ID string }
		if err := json.Unmarshal(raw, &details); err != nil || details.ID == "" {
			return nil, usage("no runtime %q. abcli runtime list shows them", x.str("runtime"))
		}
		body["runtime"] = details.ID
		runtimeID = details.ID
	}
	if x.changed("tier") || x.changed("region") {
		// A new tier stays in the service's region unless --region moves it.
		region := x.str("region")
		if region == "" && current != nil {
			region, _ = current["region_name"].(string)
		}
		tier := x.str("tier")
		if tier == "" && current != nil {
			tier, _ = current["tier_name"].(string)
		}
		id, err := x.tierID(runtimeID, tier, region)
		if err != nil {
			return nil, err
		}
		body["tier"] = id
	}
	if x.changed("edge-config") {
		body["edge_configs"] = x.list("edge-config")
	}
	ports, changed, err := x.additionalPorts(current)
	if err != nil {
		return nil, err
	}
	if changed {
		body["additional_ports"] = ports
	}
	return body, nil
}

// additionalPorts applies --additional-port-<n> and --no-additional-port(s) to the current
// ports. Slots not named keep their port.
func (x *ctx) additionalPorts(current map[string]any) ([]map[string]any, bool, error) {
	slots := map[int]map[string]any{}
	if list, ok := current["additional_ports"].([]any); ok {
		for _, item := range list {
			if p, ok := item.(map[string]any); ok {
				if slot, ok := p["slot"].(float64); ok {
					slots[int(slot)] = p
				}
			}
		}
	}
	changed := false
	if x.on("no-additional-ports") {
		slots, changed = map[int]map[string]any{}, true
	}
	for n := 1; n <= 9; n++ {
		if x.on(fmt.Sprintf("no-additional-port-%d", n)) {
			delete(slots, n)
			changed = true
		}
		value := x.str(fmt.Sprintf("additional-port-%d", n))
		if value == "" {
			continue
		}
		portText, label, _ := strings.Cut(value, ":")
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			return nil, false, usage("--additional-port-%d must be PORT or PORT:LABEL, with a port from 1 to 65535", n)
		}
		p := map[string]any{"slot": n, "port": port}
		if label != "" {
			p["label"] = label
		}
		slots[n] = p
		changed = true
	}
	keys := make([]int, 0, len(slots))
	for k := range slots {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	out := []map[string]any{}
	for _, k := range keys {
		out = append(out, slots[k])
	}
	return out, changed, nil
}

// runtimeDetails is one runtime from /api/platform/runtimes?runtime=.
type runtimeDetails struct {
	ID, Slug, Entrypoint      string
	Application, Private      bool
	CompiledDefault           bool   `json:"compiled_default"`
	DefaultPort               int    `json:"default_port"`
	ExampleEntrypoint         string `json:"example_entrypoint"`
	ExampleEntrypointEditor   string `json:"example_entrypoint_editor"`
	ExampleBuildScript        string `json:"example_build_script"`
	ExampleBuildScriptPrefill bool   `json:"example_build_script_prefill"`
	TargetBinaryExample       string `json:"target_binary_example"`
	TargetBinaryExampleEditor string `json:"target_binary_example_editor"`
	RequiredMountPath         string `json:"required_mount_path"`
	RequiredEnvs              map[string]struct {
		Default     string `json:"default"`
		Description string `json:"description"`
		Secret      bool   `json:"secret"`
		Immutable   bool   `json:"immutable"`
	} `json:"required_envs"`
	Skill string
}

// createEnv is the variables a new service starts with: the runtime's required variables at
// their defaults, overridden by --env. A required variable with no default and no --env value
// is an error, before anything is created, since some can't change after the first save.
func (x *ctx) createEnv(rt runtimeDetails) ([]map[string]any, error) {
	given := map[string]string{}
	var order []string
	pairs, err := keyValues(x.list("env"))
	if err != nil {
		return nil, err
	}
	for _, p := range pairs {
		if _, dup := given[p[0]]; !dup {
			order = append(order, p[0])
		}
		given[p[0]] = p[1]
	}
	secret := map[string]bool{}
	for _, k := range x.list("secret") {
		if _, ok := given[k]; !ok {
			return nil, usage("%s is marked with --secret but not set with --env", k)
		}
		secret[k] = true
	}
	var missing []string
	keys := make([]string, 0, len(rt.RequiredEnvs))
	for k := range rt.RequiredEnvs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		spec := rt.RequiredEnvs[k]
		if spec.Secret {
			secret[k] = true
		}
		if _, ok := given[k]; ok {
			continue
		}
		if spec.Default == "" {
			missing = append(missing, k)
			continue
		}
		given[k] = spec.Default
		order = append(order, k)
	}
	if len(missing) != 0 {
		var lines []string
		for _, k := range missing {
			lines = append(lines, "  --env "+k+"=...  "+rt.RequiredEnvs[k].Description)
		}
		return nil, usage("this runtime needs a value for %s. Pass it when creating the service:\n%s", strings.Join(missing, ", "), strings.Join(lines, "\n"))
	}
	vars := []map[string]any{}
	for _, k := range order {
		v := map[string]any{"key": k, "value": given[k]}
		if secret[k] {
			v["secret"] = true
		}
		vars = append(vars, v)
	}
	return vars, nil
}

func serviceCreate(x *ctx) error {
	runtime := x.str("runtime")
	if runtime == "" {
		var err error
		if runtime, err = x.ask("runtime", "Runtime (abcli runtime list shows them)"); err != nil {
			return err
		}
	}
	tier := x.str("tier")
	region := x.str("region")
	if tier == "" && x.interactive {
		if _, _, err := x.runtimeAndTier(runtime, "", region); err != nil {
			x.note("%s", strings.TrimPrefix(err.Error(), ErrUsage.Error()+": "))
		}
		var err error
		if tier, err = x.ask("tier", "Tier"); err != nil {
			return err
		}
	}
	runtimeID, tierID, err := x.runtimeAndTier(runtime, tier, region)
	if err != nil {
		return err
	}
	raw, err := x.get("/api/platform/runtimes", url.Values{"runtime": {runtimeID}})
	if err != nil {
		return err
	}
	var rt runtimeDetails
	_ = json.Unmarshal(raw, &rt)
	vars, err := x.createEnv(rt)
	if err != nil {
		return err
	}
	body, err := x.serviceBody(runtimeID, nil)
	if err != nil {
		return err
	}
	ns, err := x.namespace()
	if err != nil {
		return err
	}
	body["name"], body["namespace"], body["runtime"], body["tier"] = x.arg(0), ns, runtimeID, tierID
	if x.on("stopped") {
		body["desired_state"] = "stopped"
	}
	editor := body["source_code"] != nil || body["source_filename"] != nil
	if _, ok := body["type"]; !ok {
		body["type"] = "web"
		if rt.Private {
			body["type"] = "private"
		}
	}
	if _, ok := body["entrypoint"]; !ok {
		switch {
		case rt.Application && rt.Entrypoint != "":
			body["entrypoint"] = rt.Entrypoint
		case editor && rt.ExampleEntrypointEditor != "":
			body["entrypoint"] = rt.ExampleEntrypointEditor
		case rt.ExampleEntrypoint != "":
			body["entrypoint"] = rt.ExampleEntrypoint
		}
	}
	if _, ok := body["build_script"]; !ok && rt.ExampleBuildScriptPrefill && rt.ExampleBuildScript != "" {
		body["build_script"] = rt.ExampleBuildScript
	}
	if _, ok := body["port"]; !ok && rt.DefaultPort != 0 {
		body["port"] = rt.DefaultPort
	}
	if _, ok := body["compiled"]; !ok && rt.CompiledDefault {
		body["compiled"] = true
		if _, ok := body["target_binary"]; !ok {
			if editor && rt.TargetBinaryExampleEditor != "" {
				body["target_binary"] = rt.TargetBinaryExampleEditor
			} else if rt.TargetBinaryExample != "" {
				body["target_binary"] = rt.TargetBinaryExample
			}
		}
	}
	out, err := x.call(http.MethodPost, "/api/collections/services/records", nil, body)
	if err != nil {
		return err
	}
	if len(vars) != 0 {
		var created struct{ ID string }
		_ = json.Unmarshal(out, &created)
		if _, err := x.call(http.MethodPatch, "/api/services/"+pathID(created.ID)+"/env", nil, map[string]any{"set": vars}); err != nil {
			return fmt.Errorf("created %s, but setting its variables failed: %w. Set them with abcli env set %s", x.arg(0), err, x.arg(0))
		}
	}
	if rt.Application {
		x.note("Created. Deploy it with abcli service deploy %s, then finish setup with abcli action list %s.", x.arg(0), x.arg(0))
	} else {
		x.note("Created. Deploy it with abcli service deploy %s.", x.arg(0))
	}
	return x.print(out, view{Columns: nil})
}

func serviceUpdate(x *ctx) error {
	id, err := x.resolve("service", x.arg(0))
	if err != nil {
		return err
	}
	raw, err := x.get("/api/collections/services/records/"+pathID(id), nil)
	if err != nil {
		return err
	}
	var current map[string]any
	if err := decode(raw, &current); err != nil {
		return err
	}
	runtimeID, _ := current["runtime"].(string)
	body, err := x.serviceBody(runtimeID, current)
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return usage("nothing to change. abcli service update --help lists the settings")
	}
	out, err := x.call(http.MethodPatch, "/api/collections/services/records/"+pathID(id), nil, body)
	if err != nil {
		return err
	}
	return x.print(out, view{})
}

func serviceDeploy(x *ctx) error {
	id, err := x.resolve("service", x.arg(0))
	if err != nil {
		return err
	}
	body := map[string]any{}
	if ref := x.str("ref"); ref != "" {
		body["ref"] = ref
	}
	raw, err := x.call(http.MethodPost, "/api/services/"+pathID(id)+"/deploy", nil, body)
	if err != nil {
		return err
	}
	var dep struct{ ID string }
	if err := decode(raw, &dep); err != nil || dep.ID == "" {
		return x.print(raw, view{})
	}
	if x.on("detach") {
		x.note("Deploying. Follow it with abcli deployment show %s %s --wait", x.arg(0), dep.ID)
		return x.print(raw, view{Columns: []string{"id", "status", "kind"}})
	}
	return x.followDeployment(x.arg(0), dep.ID)
}

// followDeployment prints a deployment's events as they arrive until it finishes.
func (x *ctx) followDeployment(service, id string) error {
	seen := 0
	final, finished, err := x.follow(
		func() ([]byte, error) { return x.get("/api/collections/deployments/records/"+pathID(id), nil) },
		func(raw []byte) bool {
			var d struct{ Status string }
			_ = json.Unmarshal(raw, &d)
			return d.Status == "succeeded" || d.Status == "failed"
		},
		func(raw []byte) {
			var d struct {
				Events []struct{ At, Message string }
			}
			_ = json.Unmarshal(raw, &d)
			for ; seen < len(d.Events); seen++ {
				x.note("  %s", d.Events[seen].Message)
			}
		},
	)
	if err != nil {
		if final == nil {
			return err
		}
		x.note("Stopped following. The deployment keeps going: abcli deployment show %s %s --wait", service, id)
		return x.print(final, view{})
	}
	if !finished {
		return x.stillRunning("deployment", final, "succeeded or failed", []string{"deployment", "show", service, id, "--wait"}, nil)
	}
	var d struct{ Status string }
	_ = json.Unmarshal(final, &d)
	if x.format == FormatHuman {
		if d.Status == "succeeded" {
			fmt.Fprintf(x.out, "Deployed %s.\n", service)
			return nil
		}
		fmt.Fprintf(x.out, "Deployment of %s failed. See abcli release log %s.\n", service, service)
		return errors.New("deployment failed")
	}
	return x.print(final, view{})
}

// timeFlags pick a time range for observe and metrics.
var timeFlags = []flag{
	{Name: "since", Kind: kindString, Help: "How far back to look, such as 15m, 6h, or 7d."},
	{Name: "from", Kind: kindString, Help: "Start of a time range, RFC 3339."},
	{Name: "to", Kind: kindString, Help: "End of a time range, RFC 3339."},
}

func (x *ctx) timeQuery(q url.Values) url.Values {
	for _, f := range []string{"since", "from", "to"} {
		if v := x.str(f); v != "" {
			q.Set(f, v)
		}
	}
	return q
}

func (x *ctx) observe(kind string, q url.Values) error {
	ns, err := x.namespace()
	if err != nil {
		return err
	}
	raw, err := x.get("/api/namespaces/"+pathID(ns)+"/services/"+url.PathEscape(x.arg(0))+"/"+kind, q)
	if err != nil {
		return err
	}
	return x.print(raw, view{})
}

type logEntry struct {
	Timestamp, Source, Message, Method, Path string
	Status                                   int
}

func serviceLogs(x *ctx) error {
	ns, err := x.namespace()
	if err != nil {
		return err
	}
	q := url.Values{"limit": {itoa(min(max(x.num("limit"), 1), 50))}}
	for _, f := range []string{"since", "from", "to", "cursor", "source", "status", "contains"} {
		if v := x.str(f); v != "" {
			q.Set(f, v)
		}
	}
	if x.on("http") {
		q.Set("source", "http")
	}
	if x.on("counts") {
		q.Set("view", "counts")
		q.Del("limit")
		if v := x.str("step"); v != "" {
			q.Set("step", v)
		}
	}
	if ref := x.str("release"); ref != "" {
		id, err := x.resolve("release", ref, "service", x.arg(0))
		if err != nil {
			return err
		}
		q.Set("release", id)
	}
	if x.on("build") {
		q.Set("source", "build")
	}
	path := "/api/namespaces/" + pathID(ns) + "/services/" + url.PathEscape(x.arg(0)) + "/logs"
	raw, err := x.get(path, q)
	if err != nil {
		return err
	}
	if x.format != FormatHuman || x.on("counts") {
		return x.print(raw, view{})
	}
	var page struct{ Entries []logEntry }
	if err := decode(raw, &page); err != nil {
		return err
	}
	last := x.printLogs(page.Entries, "")
	if !x.on("follow") {
		if len(page.Entries) == 0 {
			fmt.Fprintln(x.out, "No log lines.")
		}
		return nil
	}
	if x.hosted {
		return nil
	}
	for {
		select {
		case <-x.Done():
			return nil
		case <-time.After(pollInterval):
		}
		fq := url.Values{"limit": {"50"}}
		for _, k := range []string{"source", "status", "contains"} {
			if v := q.Get(k); v != "" {
				fq.Set(k, v)
			}
		}
		if last != "" {
			fq.Set("from", last)
		} else {
			fq.Set("since", "1m")
		}
		raw, err := x.get(path, fq)
		if err != nil {
			return err
		}
		var next struct{ Entries []logEntry }
		if json.Unmarshal(raw, &next) == nil {
			last = x.printLogs(next.Entries, last)
		}
	}
}

// printLogs prints entries oldest first, skipping those at or before after, and returns the
// newest timestamp printed.
func (x *ctx) printLogs(entries []logEntry, after string) string {
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Timestamp < entries[j].Timestamp })
	newest := after
	for _, e := range entries {
		if after != "" && e.Timestamp <= after {
			continue
		}
		text := e.Message
		if e.Source == "http" {
			text = fmt.Sprintf("%s %s %d", e.Method, e.Path, e.Status)
		}
		fmt.Fprintf(x.out, "%s %-5s %s\n", e.Timestamp, e.Source, text)
		newest = e.Timestamp
	}
	return newest
}

func serviceBranch(x *ctx) error {
	id, err := x.resolve("service", x.arg(0))
	if err != nil {
		return err
	}
	body := map[string]any{"name": x.arg(1)}
	x.set(body, map[string]string{"ref": "ref", "join-network": "join_network"})
	if x.changed("tier") {
		raw, err := x.get("/api/collections/services/records/"+pathID(id), nil)
		if err != nil {
			return err
		}
		var svc struct {
			Runtime    string
			RegionName string `json:"region_name"`
		}
		_ = json.Unmarshal(raw, &svc)
		region := svc.RegionName
		if x.changed("region") {
			region = x.str("region")
		}
		tier, err := x.tierID(svc.Runtime, x.str("tier"), region)
		if err != nil {
			return err
		}
		body["tier"] = tier
	}
	if x.changed("env") {
		pairs, err := keyValues(x.list("env"))
		if err != nil {
			return err
		}
		vars := []map[string]any{}
		for _, p := range pairs {
			vars = append(vars, map[string]any{"key": p[0], "value": p[1]})
		}
		body["env"] = vars
	}
	raw, err := x.call(http.MethodPost, "/api/services/"+pathID(id)+"/branches", nil, body)
	if err != nil {
		return err
	}
	x.note("Created branch %s. Deploy it with abcli service deploy %s.", x.arg(1), x.arg(1))
	return x.print(raw, view{})
}

// printSource prints source lines with line numbers in a terminal.
func (x *ctx) printSource(raw []byte) error {
	if x.format != FormatHuman {
		return x.print(raw, view{})
	}
	var page struct {
		Revision string
		Lines    []struct {
			Line  int    `json:"line"`
			Text  string `json:"text"`
			Match bool   `json:"match"`
		}
		NextLine int `json:"next_line"`
	}
	if err := decode(raw, &page); err != nil {
		return err
	}
	for _, l := range page.Lines {
		mark := " "
		if l.Match {
			mark = ">"
		}
		fmt.Fprintf(x.out, "%s%5d  %s\n", mark, l.Line, l.Text)
	}
	fmt.Fprintf(x.out, "\nRevision %s", page.Revision)
	if page.NextLine != 0 {
		fmt.Fprintf(x.out, ". More from line %d", page.NextLine)
	}
	fmt.Fprintln(x.out, ".")
	return nil
}
