package abcli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
)

func init() {
	addNoun(noun{Name: "env", Short: "Set a service's environment variables", Group: "services"})
	addNoun(noun{Name: "release", Short: "See a service's releases and build logs", Group: "services"})
	addNoun(noun{Name: "deployment", Short: "See and follow a service's deployments", Group: "services"})

	addCommand(&command{
		Noun: "env", Verb: "list", Short: "List a service's variables; secret values stay hidden",
		Args:     []arg{serviceArg},
		Examples: []string{"env list web"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/services/"+pathID(id)+"/env", nil)
			if err != nil {
				return err
			}
			if x.format == FormatHuman {
				var page struct {
					Vars []struct {
						Key, Value, Stage string
						Secret, Immutable bool
					}
				}
				if err := decode(raw, &page); err != nil {
					return err
				}
				if len(page.Vars) == 0 {
					fmt.Fprintln(x.out, "No variables.")
					return nil
				}
				for _, v := range page.Vars {
					value := v.Value
					if v.Secret {
						value = "(secret)"
					}
					suffix := ""
					if v.Stage == "build" {
						suffix = "  [build]"
					}
					fmt.Fprintf(x.out, "%s=%s%s\n", v.Key, value, suffix)
				}
				return nil
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "env", Verb: "set", Short: "Add or change variables; others stay as they are", Level: LevelWrite,
		Long: "Add or change only the named variables, in one release. A running service redeploys with them. " +
			"--secret marks keys whose values are never shown again; --build marks keys used only by builds.",
		Args: []arg{serviceArg, {Name: "KEY=VALUE", Help: "Variable to set. The value is everything after the first =.", Variadic: true}},
		Flags: []flag{
			{Name: "secret", Kind: kindStrings, Help: "KEY to store as a secret. Repeat for more."},
			{Name: "build", Kind: kindStrings, Help: "KEY used only by builds. Repeat for more."},
		},
		Examples: []string{"env set web LOG_LEVEL=debug", "env set web DATABASE_URL=postgres://... --secret DATABASE_URL", "env set web NPM_TOKEN=... --secret NPM_TOKEN --build NPM_TOKEN"},
		Intents:  []string{"config", "variable", "set config"},
		Run: func(x *ctx) error {
			pairs, err := keyValues(x.rest(1))
			if err != nil {
				return err
			}
			if len(pairs) == 0 {
				return usage("name at least one KEY=VALUE")
			}
			var set []map[string]any
			for _, p := range pairs {
				v := map[string]any{"key": p[0], "value": p[1]}
				if slices.Contains(x.list("secret"), p[0]) {
					v["secret"] = true
				}
				if slices.Contains(x.list("build"), p[0]) {
					v["stage"] = "build"
				}
				set = append(set, v)
			}
			for _, k := range append(x.list("secret"), x.list("build")...) {
				if !slices.ContainsFunc(pairs, func(p [2]string) bool { return p[0] == k }) {
					return usage("%s is marked with --secret or --build but not set", k)
				}
			}
			return x.patchEnv(map[string]any{"set": set})
		},
	})
	addCommand(&command{
		Noun: "env", Verb: "unset", Short: "Remove variables", Level: LevelWrite,
		Args:     []arg{serviceArg, {Name: "KEY", Help: "Variable to remove.", Variadic: true}},
		Examples: []string{"env unset web DEBUG", "env unset web OLD_TOKEN LEGACY_URL"},
		Run: func(x *ctx) error {
			keys := x.rest(1)
			if len(keys) == 0 {
				return usage("name at least one KEY")
			}
			return x.patchEnv(map[string]any{"unset": keys})
		},
	})
	addCommand(&command{
		Noun: "env", Verb: "import", Short: "Replace every variable from a .env file", Level: LevelWrite,
		Long: "Replace a service's whole set of variables with a .env file's KEY=VALUE lines. Variables not in the file are " +
			"removed. Existing secrets stay secret.",
		Args:     []arg{serviceArg, {Name: "file", Help: "Path to a .env file (terminal only)."}},
		Flags:    []flag{yesFlag},
		Examples: []string{"env import web .env --yes"},
		Run: func(x *ctx) error {
			if x.hosted {
				return usage("env import reads a local file; use env set and env unset instead")
			}
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			f, err := os.Open(x.arg(1))
			if err != nil {
				return err
			}
			defer f.Close()
			raw, err := x.get("/api/services/"+pathID(id)+"/env", nil)
			if err != nil {
				return err
			}
			var current struct {
				Vars []struct {
					Key    string
					Secret bool
				}
			}
			_ = json.Unmarshal(raw, &current)
			secret := map[string]bool{}
			for _, v := range current.Vars {
				secret[v.Key] = v.Secret
			}
			var vars []map[string]any
			scanner := bufio.NewScanner(f)
			for scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				line = strings.TrimPrefix(line, "export ")
				key, value, ok := strings.Cut(line, "=")
				if !ok {
					return usage("%q is not KEY=VALUE", line)
				}
				value = strings.TrimSpace(value)
				if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
					value = value[1 : len(value)-1]
				}
				vars = append(vars, map[string]any{"key": strings.TrimSpace(key), "value": value, "secret": secret[strings.TrimSpace(key)]})
			}
			if err := scanner.Err(); err != nil {
				return err
			}
			if err := x.confirm(fmt.Sprintf("Replace every variable of %s with the %d in %s?", x.arg(0), len(vars), x.arg(1))); err != nil {
				return err
			}
			out, err := x.call(http.MethodPut, "/api/services/"+pathID(id)+"/env", nil, map[string]any{"vars": vars})
			if err != nil {
				return err
			}
			return x.envResult(out)
		},
	})

	addCommand(&command{
		Noun: "release", Verb: "list", Short: "List a service's releases, newest first",
		Args:     []arg{serviceArg},
		Examples: []string{"release list web"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/collections/releases/records", url.Values{"service": {id}, "perPage": {"100"}})
			if err != nil {
				return err
			}
			return x.print(sortItems(raw, "version", true), view{Columns: []string{"version", "status", "ref", "commit_sha", "reason", "created"}})
		},
	})
	addCommand(&command{
		Noun: "release", Verb: "show", Short: "Show one release",
		Args:     []arg{serviceArg, {Name: "release", Help: "Version such as v12, latest, or an ID."}},
		Examples: []string{"release show web v12", "release show web latest"},
		Run: func(x *ctx) error {
			id, err := x.resolve("release", x.arg(1), "service", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/collections/releases/records/"+pathID(id), nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "release", Verb: "log", Short: "Show a release's build output",
		Args:     []arg{serviceArg, {Name: "release", Help: "Version such as v12, or an ID. Defaults to the latest.", Optional: true}},
		Examples: []string{"release log web", "release log web v12"},
		Intents:  []string{"build log", "build failed", "why did the build fail"},
		Run: func(x *ctx) error {
			ref := x.arg(1)
			if ref == "" {
				ref = "latest"
			}
			rel, err := x.resolveRecord("release", ref, "service", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/services/"+pathID(rel["service"].(string))+"/releases/"+pathID(rel["id"].(string))+"/build-log", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})

	addCommand(&command{
		Noun: "deployment", Verb: "list", Short: "List a service's deployments, newest first",
		Args:     []arg{serviceArg},
		Examples: []string{"deployment list web"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/collections/deployments/records", url.Values{"service": {id}, "perPage": {"100"}})
			if err != nil {
				return err
			}
			return x.print(sortItems(raw, "created", true), view{Columns: []string{"id", "kind", "status", "created"}})
		},
	})
	addCommand(&command{
		Noun: "deployment", Verb: "show", Short: "Show a deployment, or follow it with --wait",
		Args:     []arg{serviceArg, {Name: "deployment", Help: "latest, a release version such as v12, or an ID. Defaults to latest.", Optional: true}},
		Flags:    []flag{waitFlag},
		Examples: []string{"deployment show web", "deployment show web --wait"},
		Intents:  []string{"deploy status", "is the deploy done"},
		Run: func(x *ctx) error {
			ref := x.arg(1)
			if ref == "" {
				ref = "latest"
			}
			id, err := x.resolve("deployment", ref, "service", x.arg(0))
			if err != nil {
				return err
			}
			if x.on("wait") {
				return x.followDeployment(x.arg(0), id)
			}
			raw, err := x.get("/api/collections/deployments/records/"+pathID(id), nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
}

func (x *ctx) patchEnv(body map[string]any) error {
	id, err := x.resolve("service", x.arg(0))
	if err != nil {
		return err
	}
	out, err := x.call(http.MethodPatch, "/api/services/"+pathID(id)+"/env", nil, body)
	if err != nil {
		return err
	}
	return x.envResult(out)
}

func (x *ctx) envResult(out []byte) error {
	var result struct {
		Changed    bool
		Deployment *struct{ ID string }
	}
	_ = json.Unmarshal(out, &result)
	done := "No change."
	switch {
	case result.Deployment != nil:
		done = "Saved. " + x.arg(0) + " is redeploying with them: abcli deployment show " + x.arg(0) + " --wait"
	case result.Changed:
		done = "Saved. They apply on the next deploy."
	}
	return x.print(out, view{Done: done})
}

// sortItems sorts a records page's items by field.
func sortItems(raw []byte, field string, descending bool) []byte {
	var page map[string]any
	if json.Unmarshal(raw, &page) != nil {
		return raw
	}
	items, ok := page["items"].([]any)
	if !ok {
		return raw
	}
	key := func(i int) string {
		m, _ := items[i].(map[string]any)
		switch v := m[field].(type) {
		case float64:
			return fmt.Sprintf("%020.0f", v)
		case string:
			return v
		}
		return ""
	}
	sorted := make([]any, len(items))
	copy(sorted, items)
	idx := indexes(len(items))
	slices.SortStableFunc(idx, func(a, b int) int {
		c := strings.Compare(key(a), key(b))
		if descending {
			return -c
		}
		return c
	})
	for i, j := range idx {
		sorted[i] = items[j]
	}
	page["items"] = sorted
	out, err := json.Marshal(orderedPage(page))
	if err != nil {
		return raw
	}
	return out
}

func indexes(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// orderedPage keeps a records page's fields in their usual order.
func orderedPage(page map[string]any) any { return page }
