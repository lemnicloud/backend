package abcli

import (
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

func init() {
	addNoun(noun{Name: "secret", Short: "Store Git and S3 credentials", Group: "namespace"})
	addNoun(noun{Name: "job", Short: "Schedule volume snapshots and backups", Group: "storage"})
	addNoun(noun{Name: "webhook", Short: "Deploy a service when its repository changes", Group: "services"})
	addNoun(noun{Name: "member", Short: "Manage who can use the namespace", Group: "namespace"})

	secretFlags := []flag{
		{Name: "kind", Kind: kindString, Help: "git_https, git_ssh, or s3. Can't change later."},
		{Name: "username", Kind: kindString, Help: "Git HTTPS username."},
		{Name: "password", Kind: kindString, Help: "Git HTTPS password or token."},
		{Name: "private-key-file", Kind: kindString, Help: "Git SSH private key file (terminal only)."},
		{Name: "private-key", Kind: kindString, Help: "Git SSH private key, inline."},
		{Name: "passphrase", Kind: kindString, Help: "Git SSH key passphrase."},
		{Name: "generate", Kind: kindBool, Help: "Generate an SSH key or S3 credential instead of supplying one."},
	}
	secretBody := func(x *ctx) (map[string]any, error) {
		body := map[string]any{}
		x.set(body, map[string]string{"kind": "kind", "username": "username", "password": "password", "private-key": "private_key", "passphrase": "passphrase", "generate": "generate"})
		if f := x.str("private-key-file"); f != "" {
			if x.hosted {
				return nil, usage("--private-key-file reads a local file; pass --private-key instead")
			}
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, err
			}
			body["private_key"] = string(b)
		}
		return body, nil
	}
	addCommand(&command{
		Noun: "secret", Verb: "list", Short: "List secrets; values stay hidden",
		Examples: []string{"secret list"},
		Run: func(x *ctx) error {
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			raw, err := x.get("/api/namespaces/"+pathID(ns)+"/secrets", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"name", "kind", "username", "fingerprint", "access_key_id", "created"}})
		},
	})
	addCommand(&command{
		Noun: "secret", Verb: "create", Short: "Create a secret", Level: LevelWrite,
		Long:     "Create a secret. A Git credential lets services deploy from a private repository (abcli service create --git-secret).",
		Args:     []arg{{Name: "name", Help: "Secret name."}},
		Flags:    secretFlags,
		Examples: []string{"secret create deploy-token --kind git_https --username deploy --password ghp_...", "secret create deploy-key --kind git_ssh --generate"},
		Run: func(x *ctx) error {
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			body, err := secretBody(x)
			if err != nil {
				return err
			}
			if body["kind"] == nil {
				return usage("--kind is required: git_https, git_ssh, or s3")
			}
			body["name"] = x.arg(0)
			raw, err := x.call(http.MethodPost, "/api/namespaces/"+pathID(ns)+"/secrets", nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "secret", Verb: "update", Short: "Change a secret's name or values", Level: LevelWrite,
		Args:     []arg{{Name: "secret", Help: "Secret name."}},
		Flags:    append([]flag{{Name: "name", Kind: kindString, Help: "New name."}}, secretFlags[1:]...),
		Examples: []string{"secret update deploy-token --password ghp_new..."},
		Run: func(x *ctx) error {
			id, err := x.resolve("secret", x.arg(0))
			if err != nil {
				return err
			}
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			body, err := secretBody(x)
			if err != nil {
				return err
			}
			x.set(body, map[string]string{"name": "name"})
			if len(body) == 0 {
				return usage("nothing to change")
			}
			raw, err := x.call(http.MethodPatch, "/api/namespaces/"+pathID(ns)+"/secrets/"+pathID(id), nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "secret", Verb: "delete", Short: "Delete a secret", Level: LevelDelete,
		Args:     []arg{{Name: "secret", Help: "Secret name."}},
		Flags:    []flag{yesFlag},
		Examples: []string{"secret delete deploy-token --yes"},
		Run: func(x *ctx) error {
			id, err := x.resolve("secret", x.arg(0))
			if err != nil {
				return err
			}
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			if err := x.confirm("Delete secret " + x.arg(0) + "?"); err != nil {
				return err
			}
			raw, err := x.call(http.MethodDelete, "/api/namespaces/"+pathID(ns)+"/secrets/"+pathID(id), nil, nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Done: "Deleted " + x.arg(0) + "."})
		},
	})

	jobFlags := []flag{
		{Name: "kind", Kind: kindString, Help: "snapshot or export. Can't change later."},
		{Name: "volume", Kind: kindString, Help: "Volume the job runs on. Can't change later."},
		{Name: "schedule", Kind: kindString, Help: "Five-field cron expression, such as \"0 3 * * *\"."},
		{Name: "timezone", Kind: kindString, Help: "Time zone of the schedule, such as UTC or Asia/Jakarta."},
		{Name: "keep-last", Kind: kindInt, Help: "How many snapshots or exports to keep."},
		{Name: "config", Kind: kindStrings, Help: "Other KEY=VALUE setting for the kind. Repeat for more."},
		{Name: "disabled", Kind: kindBool, Help: "Pause the job."},
	}
	jobBody := func(x *ctx, current map[string]any) (map[string]any, error) {
		body := map[string]any{}
		for k, v := range current {
			switch k {
			case "name", "kind", "target_id", "expression", "timezone", "enabled", "config":
				body[k] = v
			}
		}
		x.set(body, map[string]string{"schedule": "expression", "timezone": "timezone"})
		if x.changed("kind") {
			kind := x.str("kind")
			if !strings.Contains(kind, ".") {
				kind = "volume." + kind
			}
			body["kind"] = kind
		}
		if x.changed("volume") {
			id, err := x.resolve("volume", x.str("volume"))
			if err != nil {
				return nil, err
			}
			body["target_id"] = id
		}
		if x.changed("disabled") {
			body["enabled"] = !x.on("disabled")
		} else if _, ok := body["enabled"]; !ok {
			body["enabled"] = true
		}
		config, _ := body["config"].(map[string]any)
		if config == nil {
			config = map[string]any{}
		}
		if x.changed("keep-last") {
			config["keep_last"] = x.num("keep-last")
		}
		pairs, err := keyValues(x.list("config"))
		if err != nil {
			return nil, err
		}
		for _, p := range pairs {
			config[p[0]] = typedValue(p[1])
		}
		body["config"] = config
		return body, nil
	}
	addCommand(&command{
		Noun: "job", Verb: "list", Short: "List scheduled jobs",
		Examples: []string{"job list"},
		Run: func(x *ctx) error {
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			raw, err := x.get("/api/namespaces/"+pathID(ns)+"/scheduled-jobs", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"name", "kind", "expression", "timezone", "enabled", "next_run", "last_status"}})
		},
	})
	jobByName := func(x *ctx) (string, string, error) {
		id, err := x.resolve("job", x.arg(0))
		if err != nil {
			return "", "", err
		}
		ns, err := x.namespace()
		return ns, id, err
	}
	addCommand(&command{
		Noun: "job", Verb: "show", Short: "Show a scheduled job",
		Args:     []arg{{Name: "job", Help: "Job name."}},
		Examples: []string{"job show nightly"},
		Run: func(x *ctx) error {
			ns, id, err := jobByName(x)
			if err != nil {
				return err
			}
			raw, err := x.get("/api/namespaces/"+pathID(ns)+"/scheduled-jobs/"+pathID(id), nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "job", Verb: "create", Short: "Schedule snapshots or exports of a volume", Level: LevelWrite,
		Args:     []arg{{Name: "name", Help: "Job name."}},
		Flags:    jobFlags,
		Examples: []string{"job create nightly --kind snapshot --volume data --schedule \"0 3 * * *\" --timezone UTC --keep-last 7"},
		Run: func(x *ctx) error {
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			body, err := jobBody(x, nil)
			if err != nil {
				return err
			}
			body["name"] = x.arg(0)
			for _, required := range []string{"kind", "target_id", "expression"} {
				if body[required] == nil {
					return usage("--kind, --volume, and --schedule are required")
				}
			}
			if body["timezone"] == nil {
				body["timezone"] = "UTC"
			}
			raw, err := x.call(http.MethodPost, "/api/namespaces/"+pathID(ns)+"/scheduled-jobs", nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "job", Verb: "update", Short: "Change a scheduled job", Level: LevelWrite,
		Args:     []arg{{Name: "job", Help: "Job name."}},
		Flags:    append([]flag{{Name: "name", Kind: kindString, Help: "New name."}}, jobFlags[2:]...),
		Examples: []string{"job update nightly --schedule \"0 4 * * *\"", "job update nightly --disabled"},
		Run: func(x *ctx) error {
			ns, id, err := jobByName(x)
			if err != nil {
				return err
			}
			raw, err := x.get("/api/namespaces/"+pathID(ns)+"/scheduled-jobs/"+pathID(id), nil)
			if err != nil {
				return err
			}
			var current map[string]any
			if err := decode(raw, &current); err != nil {
				return err
			}
			body, err := jobBody(x, current)
			if err != nil {
				return err
			}
			x.set(body, map[string]string{"name": "name"})
			out, err := x.call(http.MethodPut, "/api/namespaces/"+pathID(ns)+"/scheduled-jobs/"+pathID(id), nil, body)
			if err != nil {
				return err
			}
			return x.print(out, view{})
		},
	})
	addCommand(&command{
		Noun: "job", Verb: "delete", Short: "Delete a scheduled job", Level: LevelDelete,
		Args:     []arg{{Name: "job", Help: "Job name."}},
		Flags:    []flag{yesFlag},
		Examples: []string{"job delete nightly --yes"},
		Run: func(x *ctx) error {
			ns, id, err := jobByName(x)
			if err != nil {
				return err
			}
			if err := x.confirm("Delete job " + x.arg(0) + "?"); err != nil {
				return err
			}
			raw, err := x.call(http.MethodDelete, "/api/namespaces/"+pathID(ns)+"/scheduled-jobs/"+pathID(id), nil, nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Done: "Deleted " + x.arg(0) + "."})
		},
	})
	addCommand(&command{
		Noun: "job", Verb: "run", Short: "Run a scheduled job now", Level: LevelWrite,
		Args:     []arg{{Name: "job", Help: "Job name."}},
		Examples: []string{"job run nightly"},
		Run: func(x *ctx) error {
			ns, id, err := jobByName(x)
			if err != nil {
				return err
			}
			raw, err := x.call(http.MethodPost, "/api/namespaces/"+pathID(ns)+"/scheduled-jobs/"+pathID(id)+"/run", nil, map[string]any{})
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "job", Verb: "runs", Short: "List a scheduled job's recent runs",
		Args:     []arg{{Name: "job", Help: "Job name."}},
		Examples: []string{"job runs nightly"},
		Run: func(x *ctx) error {
			ns, id, err := jobByName(x)
			if err != nil {
				return err
			}
			raw, err := x.get("/api/namespaces/"+pathID(ns)+"/scheduled-jobs/"+pathID(id)+"/runs", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"run_key", "status", "error", "created"}})
		},
	})

	webhookByName := func(x *ctx) (string, string, error) {
		hook, err := x.resolveRecord("webhook", x.arg(1), "service", x.arg(0))
		if err != nil {
			return "", "", err
		}
		return hook["service"].(string), hook["id"].(string), nil
	}
	webhookFlags := []flag{{Name: "kind", Kind: kindString, Help: "github, gitlab, gitea, or generic."}}
	addCommand(&command{
		Noun: "webhook", Verb: "list", Short: "List a service's deploy webhooks",
		Args:     []arg{serviceArg},
		Examples: []string{"webhook list web"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/services/"+pathID(id)+"/webhooks", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"name", "kind", "last_delivery_at", "created"}})
		},
	})
	addCommand(&command{
		Noun: "webhook", Verb: "create", Short: "Create a deploy webhook; its URL and secret are shown once", Level: LevelWrite,
		Args:     []arg{serviceArg, {Name: "name", Help: "Webhook name, unique within the service."}},
		Flags:    webhookFlags,
		Examples: []string{"webhook create web main --kind github"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			body := map[string]any{"name": x.arg(1), "kind": "generic"}
			x.set(body, map[string]string{"kind": "kind"})
			raw, err := x.call(http.MethodPost, "/api/services/"+pathID(id)+"/webhooks", nil, body)
			if err != nil {
				return err
			}
			x.note("Add the URL and secret below to your repository's webhooks. The secret isn't shown again.")
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "webhook", Verb: "update", Short: "Rename a webhook or change its kind", Level: LevelWrite,
		Args:     []arg{serviceArg, {Name: "webhook", Help: "Webhook name."}},
		Flags:    append([]flag{{Name: "name", Kind: kindString, Help: "New name."}}, webhookFlags...),
		Examples: []string{"webhook update web main --kind gitlab"},
		Run: func(x *ctx) error {
			service, id, err := webhookByName(x)
			if err != nil {
				return err
			}
			body := map[string]any{}
			x.set(body, map[string]string{"name": "name", "kind": "kind"})
			if len(body) == 0 {
				return usage("nothing to change")
			}
			raw, err := x.call(http.MethodPatch, "/api/services/"+pathID(service)+"/webhooks/"+pathID(id), nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "webhook", Verb: "rotate", Short: "Replace a webhook's secret; the new one is shown once", Level: LevelWrite,
		Args:     []arg{serviceArg, {Name: "webhook", Help: "Webhook name."}},
		Examples: []string{"webhook rotate web main"},
		Run: func(x *ctx) error {
			service, id, err := webhookByName(x)
			if err != nil {
				return err
			}
			raw, err := x.call(http.MethodPost, "/api/services/"+pathID(service)+"/webhooks/"+pathID(id)+"/rotate", nil, map[string]any{})
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "webhook", Verb: "delete", Short: "Delete a webhook", Level: LevelDelete,
		Args:     []arg{serviceArg, {Name: "webhook", Help: "Webhook name."}},
		Flags:    []flag{yesFlag},
		Examples: []string{"webhook delete web main --yes"},
		Run: func(x *ctx) error {
			service, id, err := webhookByName(x)
			if err != nil {
				return err
			}
			if err := x.confirm("Delete webhook " + x.arg(1) + " of " + x.arg(0) + "?"); err != nil {
				return err
			}
			raw, err := x.call(http.MethodDelete, "/api/services/"+pathID(service)+"/webhooks/"+pathID(id), nil, nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Done: "Deleted " + x.arg(1) + "."})
		},
	})
	addCommand(&command{
		Noun: "webhook", Verb: "deliveries", Short: "List a webhook's recent deliveries",
		Args:     []arg{serviceArg, {Name: "webhook", Help: "Webhook name."}},
		Examples: []string{"webhook deliveries web main"},
		Run: func(x *ctx) error {
			service, id, err := webhookByName(x)
			if err != nil {
				return err
			}
			raw, err := x.get("/api/services/"+pathID(service)+"/webhooks/"+pathID(id)+"/deliveries", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})

	addCommand(&command{
		Noun: "member", Verb: "list", Short: "List the namespace's members and roles",
		Examples: []string{"member list"},
		Run: func(x *ctx) error {
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			raw, err := x.get("/api/namespaces/"+pathID(ns)+"/members", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"handle", "name", "role"}})
		},
	})
	roleFlag := flag{Name: "role", Kind: kindString, Help: "owner, admin, developer, or viewer.", Required: true}
	addCommand(&command{
		Noun: "member", Verb: "add", Short: "Add someone to the namespace", Level: LevelWrite,
		Args:     []arg{{Name: "handle", Help: "Their account handle."}},
		Flags:    []flag{roleFlag},
		Examples: []string{"member add erin --role developer"},
		Run: func(x *ctx) error {
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			if x.str("role") == "" {
				return usage("--role is required: owner, admin, developer, or viewer")
			}
			raw, err := x.call(http.MethodPost, "/api/namespaces/"+pathID(ns)+"/members", nil, map[string]any{"handle": x.arg(0), "role": x.str("role")})
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "member", Verb: "update", Short: "Change a member's role", Level: LevelWrite,
		Args:     []arg{{Name: "handle", Help: "Their account handle."}},
		Flags:    []flag{roleFlag},
		Examples: []string{"member update erin --role admin"},
		Run: func(x *ctx) error {
			id, err := x.resolve("member", x.arg(0))
			if err != nil {
				return err
			}
			if x.str("role") == "" {
				return usage("--role is required: owner, admin, developer, or viewer")
			}
			raw, err := x.call(http.MethodPatch, "/api/collections/namespace_members/records/"+pathID(id), nil, map[string]any{"role": x.str("role")})
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "member", Verb: "remove", Short: "Remove someone from the namespace", Level: LevelDelete,
		Args:     []arg{{Name: "handle", Help: "Their account handle."}},
		Flags:    []flag{yesFlag},
		Examples: []string{"member remove erin --yes"},
		Run: func(x *ctx) error {
			id, err := x.resolve("member", x.arg(0))
			if err != nil {
				return err
			}
			if err := x.confirm("Remove " + x.arg(0) + " from the namespace?"); err != nil {
				return err
			}
			raw, err := x.call(http.MethodDelete, "/api/collections/namespace_members/records/"+pathID(id), nil, nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Done: "Removed " + x.arg(0) + "."})
		},
	})

	addNoun(noun{Name: "region", Short: "See the regions services can run in", Group: "platform"})
	addNoun(noun{Name: "runtime", Short: "See the runtimes services can use", Group: "platform"})
	addNoun(noun{Name: "tier", Short: "See the sizes services can run at", Group: "platform"})
	addNoun(noun{Name: "platform", Short: "See platform settings", Group: "platform"})
	addCommand(&command{
		Noun: "region", Verb: "list", Short: "List regions with their domains",
		Long:     "List the regions with tiers on offer. A service runs in its tier's region, and a network belongs to one region. A region's services domain is where its services get their URLs.",
		Examples: []string{"region list"},
		Intents:  []string{"location", "where", "datacenter", "country"},
		Run: func(x *ctx) error {
			raw, err := x.get("/api/platform/regions", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"name", "display_name", "country", "services_domain", "s3_domain", "ondemand_available"}})
		},
	})
	addCommand(&command{
		Noun: "runtime", Verb: "list", Short: "List runtimes with their minimum size and smallest tier",
		Examples: []string{"runtime list"},
		Run: func(x *ctx) error {
			raw, err := x.get("/api/platform/runtimes", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"slug", "name", "application", "min_cpu", "min_memory_mb", "skill"}})
		},
	})
	addCommand(&command{
		Noun: "runtime", Verb: "show", Short: "Show a runtime: its defaults, variables, and tiers",
		Long:     "Show a runtime in full: its start command, build script, and example source, its required variables, every tier it can use, smallest first, and its skill for agents.",
		Args:     []arg{{Name: "runtime", Help: "Runtime slug, such as node-24."}},
		Examples: []string{"runtime show node-24"},
		Run: func(x *ctx) error {
			raw, err := x.get("/api/platform/runtimes", url.Values{"runtime": {x.arg(0)}})
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "tier", Verb: "list", Short: "List tiers by region and model",
		Args:     []arg{{Name: "runtime", Help: "Only tiers this runtime can use.", Optional: true}},
		Flags:    []flag{{Name: "region", Kind: kindString, Help: "Only tiers in this region, such as sgp1."}},
		Examples: []string{"tier list", "tier list node-24", "tier list --region sgp1"},
		Run: func(x *ctx) error {
			models, err := x.models()
			if err != nil {
				return err
			}
			raw, err := x.get("/api/platform/models", nil)
			if err != nil {
				return err
			}
			var full []map[string]any
			if err := decode(raw, &full); err != nil {
				return x.print(raw, view{})
			}
			var rows []map[string]any
			for i, m := range full {
				if r := x.str("region"); r != "" && !strings.EqualFold(models[i].Region.Name, r) && models[i].Region.ID != r {
					continue
				}
				if x.arg(0) != "" {
					match := false
					for _, r := range models[i].Runtimes {
						if r.Slug == x.arg(0) || r.ID == x.arg(0) {
							match = true
						}
					}
					if !match {
						continue
					}
				}
				tiers, _ := m["tiers"].([]any)
				for _, t := range tiers {
					tier, _ := t.(map[string]any)
					row := map[string]any{"region": models[i].Region.Name, "model": m["name"]}
					for _, k := range []string{"name", "cpu", "memory_mb", "credits_per_hour"} {
						row[k] = tier[k]
					}
					rows = append(rows, row)
				}
			}
			return x.printValue(rows, view{Columns: []string{"region", "model", "name", "cpu", "memory_mb", "credits_per_hour"}})
		},
	})
	addCommand(&command{
		Noun: "platform", Verb: "info", Short: "Show the platform settings a client needs",
		Examples: []string{"platform info"},
		Run: func(x *ctx) error {
			raw, err := x.get("/api/platform/info", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})

	addCommand(&command{
		Verb: "api", Short: "Send a raw API request", Level: LevelWrite,
		Long: "Send a raw request to the Angelbase API, for operations no command covers. The path starts with /api/. " +
			"Under MCP, GET runs with the read tool, DELETE with the delete tool, and the rest with the write tool.",
		Args: []arg{{Name: "method", Help: "GET, POST, PUT, PATCH, or DELETE."}, {Name: "path", Help: "Path such as /api/platform/info."}},
		Flags: []flag{
			{Name: "data", Kind: kindString, Help: "Request body as JSON."},
			{Name: "field", Short: "f", Kind: kindStrings, Help: "KEY=VALUE body field; numbers and true/false keep their type. Repeat for more."},
		},
		Examples: []string{"api GET /api/platform/info", "api PATCH /api/collections/services/records/svc000000000001 -f cell_count=2"},
		Run: func(x *ctx) error {
			method := strings.ToUpper(x.arg(0))
			path := x.arg(1)
			if !strings.HasPrefix(path, "/api/") {
				return usage("the path must start with /api/")
			}
			var body any
			if data := x.str("data"); data != "" {
				body = rawJSON(data)
			}
			if fields := x.list("field"); len(fields) != 0 {
				pairs, err := keyValues(fields)
				if err != nil {
					return err
				}
				m := map[string]any{}
				for _, p := range pairs {
					m[p[0]] = typedValue(p[1])
				}
				body = m
			}
			p, rawQuery, _ := strings.Cut(path, "?")
			q, _ := url.ParseQuery(rawQuery)
			raw, err := x.call(method, p, q, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
}

// typedValue keeps numbers and booleans typed in a KEY=VALUE setting.
func typedValue(s string) any {
	if b, err := strconv.ParseBool(s); err == nil && (s == "true" || s == "false") {
		return b
	}
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		return n
	}
	return s
}

// rawJSON passes a JSON body through unchanged.
type rawJSON string

func (r rawJSON) MarshalJSON() ([]byte, error) { return []byte(r), nil }
