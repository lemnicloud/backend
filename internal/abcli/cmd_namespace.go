package abcli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

func init() {
	addNoun(noun{Name: "namespace", Short: "Choose a namespace and see its usage and activity", Group: "namespace"})

	addCommand(&command{
		Noun: "namespace", Verb: "list", Short: "List the namespaces you can reach",
		Examples: []string{"namespace list"},
		Run: func(x *ctx) error {
			raw, err := x.get("/api/collections/namespaces/records", url.Values{"perPage": {"200"}, "fields": {"id,slug,kind,credits,allowance_credit,created"}})
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"slug", "kind", "id"}})
		},
	})
	addCommand(&command{
		Noun: "namespace", Verb: "show", Short: "Show a namespace, its limits, and how it was selected",
		Args:     []arg{{Name: "namespace", Help: "Namespace slug. Defaults to the current namespace.", Optional: true}},
		Examples: []string{"namespace show", "namespace show acme"},
		Run: func(x *ctx) error {
			client := x.client
			if ref := x.arg(0); ref != "" {
				client = client.WithNamespace(ref)
			}
			id, err := client.namespaceID(x)
			if err != nil {
				return err
			}
			raw, err := x.get("/api/collections/namespaces/records/"+pathID(id), nil)
			if err != nil {
				return err
			}
			if x.arg(0) == "" {
				x.note("Selected by %s.", x.namespaceSource())
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "namespace", Verb: "use", Short: "Save the namespace commands act in",
		Long:     "Save the namespace commands act in. --namespace and " + NamespaceEnv + " override it.",
		Args:     []arg{{Name: "namespace", Help: "Namespace slug."}},
		Examples: []string{"namespace use acme"},
		Run: func(x *ctx) error {
			if x.hosted {
				return usage("pass --namespace on each command instead; MCP saves no state")
			}
			client := x.client.WithNamespace(x.arg(0))
			if _, err := client.namespaceID(x); err != nil {
				return err
			}
			if err := writeSavedNamespace(x.env.origin, x.arg(0)); err != nil {
				return err
			}
			return x.print(mustJSON(map[string]string{"namespace": x.arg(0)}), view{Done: "Commands now act in " + x.arg(0) + "."})
		},
	})
	addCommand(&command{
		Noun: "namespace", Verb: "update", Short: "Rename a namespace", Level: LevelWrite,
		Args:     []arg{{Name: "namespace", Help: "Namespace slug.", Optional: true}},
		Flags:    []flag{{Name: "name", Kind: kindString, Help: "Display name."}},
		Examples: []string{"namespace update acme --name \"Acme Inc\""},
		Run: func(x *ctx) error {
			client := x.client
			if ref := x.arg(0); ref != "" {
				client = client.WithNamespace(ref)
			}
			id, err := client.namespaceID(x)
			if err != nil {
				return err
			}
			body := map[string]any{}
			x.set(body, map[string]string{"name": "name"})
			if len(body) == 0 {
				return usage("nothing to change. Pass --name")
			}
			raw, err := x.call(http.MethodPatch, "/api/collections/namespaces/records/"+pathID(id), nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "namespace", Verb: "usage", Short: "Show credit and resource usage",
		Examples: []string{"namespace usage"},
		Run: func(x *ctx) error {
			id, err := x.namespace()
			if err != nil {
				return err
			}
			raw, err := x.get("/api/namespaces/"+pathID(id)+"/usage", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "namespace", Verb: "activity", Short: "Show the namespace's activity log",
		Flags: []flag{
			{Name: "since", Kind: kindString, Help: "Only events after this time, such as 24h or 2026-12-01."},
			{Name: "action", Kind: kindString, Help: "Only this action, such as deployment.requested."},
			{Name: "limit", Kind: kindInt, Default: "50", Help: "Most events to show."},
			{Name: "cursor", Kind: kindString, Help: "Next page cursor from a previous result."},
		},
		Examples: []string{"namespace activity --since 24h"},
		Run: func(x *ctx) error {
			id, err := x.namespace()
			if err != nil {
				return err
			}
			q := url.Values{"limit": {itoa(x.num("limit"))}}
			for _, f := range []string{"since", "action", "cursor"} {
				if v := x.str(f); v != "" {
					q.Set(f, v)
				}
			}
			raw, err := x.get("/api/namespaces/"+pathID(id)+"/activity", q)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"created", "action", "actor_name", "resource_name", "result"}})
		},
	})

	addCommand(&command{
		Verb: "whoami", Short: "Show who you are signed in as and the current namespace",
		Examples: []string{"whoami"},
		Run: func(x *ctx) error {
			out := map[string]any{}
			if raw, err := x.call(http.MethodGet, "/api/whoami", nil, nil); err == nil {
				var me map[string]any
				if json.Unmarshal(raw, &me) == nil {
					for k, v := range me {
						out[k] = v
					}
				}
			}
			if id, err := x.namespace(); err == nil {
				if raw, err := x.get("/api/collections/namespaces/records/"+pathID(id), url.Values{"fields": {"id,slug"}}); err == nil {
					var ns struct{ Slug string }
					if json.Unmarshal(raw, &ns) == nil {
						out["namespace"] = ns.Slug
						out["namespace_selected_by"] = x.namespaceSource()
					}
				}
			} else {
				out["namespace"] = ""
				out["namespace_note"] = err.Error()
			}
			return x.printValue(out, view{})
		},
	})
}

// namespaceSource says how the current namespace was chosen.
func (x *ctx) namespaceSource() string {
	switch {
	case x.rootNamespace != nil && *x.rootNamespace != "":
		return "--namespace"
	case x.env != nil && x.env.envNamespace != "":
		return NamespaceEnv
	case x.env != nil && x.env.savedNamespace() != "":
		return "abcli namespace use"
	}
	return "being your only namespace"
}

func mustJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

func namespaceFile(origin string) (string, error) {
	if origin == "" {
		origin = DefaultOrigin
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(strings.TrimRight(origin, "/")))
	return filepath.Join(config, "abcli", "namespace-"+hex.EncodeToString(hash[:])+".json"), nil
}

func readSavedNamespace(origin string) string {
	file, err := namespaceFile(origin)
	if err != nil {
		return ""
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	var saved struct{ Namespace string }
	if json.Unmarshal(raw, &saved) != nil {
		return ""
	}
	return saved.Namespace
}

func writeSavedNamespace(origin, namespace string) error {
	file, err := namespaceFile(origin)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	if namespace == "" {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return os.WriteFile(file, []byte(fmt.Sprintf("{\"namespace\":%q}\n", namespace)), 0o600)
}
