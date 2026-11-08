package migrations

import (
	"regexp"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// DNSLabel is the pattern for handles, namespace slugs and other names that may
// end up in hostnames or ZFS dataset names. One DNS label, at most 63 characters.
const DNSLabel = `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`

var DNSLabelRe = regexp.MustCompile(DNSLabel)

// ServiceName is a DNS label of 3 to 63 characters. The public hostname is
// <name>.<namespace slug>.<services domain>, so the name is its own label. A service is named
// with at most ServiceNameMax characters, which leaves room for its branches' names, up to
// the label's 63. Migrations write out the pattern they set rather than using this.
const ServiceName = `^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`

// ServiceNameMax is the longest name a service other than a branch can have. A branch's name,
// its parent's and a suffix, can take the whole label.
const ServiceNameMax = 50

var ServiceNameRe = regexp.MustCompile(ServiceName)

// Slug is a namespace slug or a user handle: one DNS label of at most 24
// characters, with no "--". The limit is unchanged from the earlier one-label hostname.
const Slug = `^[a-z0-9]+(-[a-z0-9]+)*$`

var SlugRe = regexp.MustCompile(Slug)

const (
	usersOnly  = `@request.auth.collectionName = "users"`
	readerRule = `namespace.readers.id ?= @request.auth.id`
	writerRule = `namespace.writers.id ?= @request.auth.id`
)

func init() {
	m.Register(up, down)
}

// Every collection in v0, in dependency order. See docs/collections.md.
var v0Collections = []string{
	"instances", "deployments", "releases", "secrets", "service_config", "services",
	"namespace_members", "namespaces", "runtime_versions", "runtimes", "platform_config",
	"edges", "pool_join_tokens", "runners", "tiers", "runner_pools",
}

func up(app core.App) error {
	ids := map[string]string{}
	save := func(c *core.Collection) error {
		if err := app.Save(c); err != nil {
			return err
		}
		ids[c.Name] = c.Id
		return nil
	}
	rel := func(name, target string, required bool, max int, cascade bool) *core.RelationField {
		return &core.RelationField{Name: name, CollectionId: ids[target], Required: required, MaxSelect: max, CascadeDelete: cascade}
	}

	// users: add the handle, which is also the personal namespace's slug.
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	users.Fields.Add(&core.TextField{Name: "handle", Required: true, Max: 63, Pattern: DNSLabel})
	users.AddIndex("idx_users_handle", true, "handle", "")
	if err := save(users); err != nil {
		return err
	}

	// ---- platform config (operator-managed, empty at install) ----

	pools := core.NewBaseCollection("runner_pools")
	pools.Fields.Add(
		&core.TextField{Name: "name", Required: true, Max: 63, Pattern: DNSLabel},
		&core.SelectField{Name: "arch", Required: true, MaxSelect: 1, Values: []string{"amd64", "aarch64"}},
		&core.NumberField{Name: "cpu_overcommit", Required: true, Min: types.Pointer(1.0)},
		// Jail memory must always fit in RAM: hosts may have swap, jails never use it.
		&core.NumberField{Name: "memory_overcommit", Required: true, Min: types.Pointer(0.1), Max: types.Pointer(1.0)},
		&core.NumberField{Name: "reserved_cpu", Min: types.Pointer(0.0)},
		&core.NumberField{Name: "reserved_memory", OnlyInt: true, Min: types.Pointer(0.0), Help: "bytes"},
		&core.JSONField{Name: "labels"},
	)
	addTimestamps(pools)
	pools.AddIndex("idx_runner_pools_name", true, "name", "")
	if err := save(pools); err != nil {
		return err
	}

	tiers := core.NewBaseCollection("tiers")
	tiers.ListRule = types.Pointer(usersOnly + ` && enabled = true && public = true`)
	tiers.ViewRule = tiers.ListRule
	tiers.Fields.Add(
		&core.TextField{Name: "name", Required: true, Max: 63, Pattern: DNSLabel},
		rel("pool", "runner_pools", true, 1, false),
		&core.NumberField{Name: "cpu", Required: true, Min: types.Pointer(0.01)},
		&core.NumberField{Name: "memory_mb", Required: true, OnlyInt: true, Min: types.Pointer(1.0)},
		&core.NumberField{Name: "max_processes", OnlyInt: true, Min: types.Pointer(1.0)},
		&core.NumberField{Name: "max_open_files", OnlyInt: true, Min: types.Pointer(1.0)},
		&core.BoolField{Name: "public"},
		&core.NumberField{Name: "sort_order", OnlyInt: true},
		&core.BoolField{Name: "enabled"},
	)
	addTimestamps(tiers)
	tiers.AddIndex("idx_tiers_name", true, "name", "")
	if err := save(tiers); err != nil {
		return err
	}

	runners := core.NewAuthCollection("runners")
	runners.Fields.Add(
		&core.TextField{Name: "name", Required: true, Max: 63, Pattern: DNSLabel},
		rel("pool", "runner_pools", true, 1, false),
		&core.SelectField{Name: "status", MaxSelect: 1, Values: []string{"registering", "ready", "draining", "dead"}},
		&core.TextField{Name: "machine_arch"},
		&core.NumberField{Name: "osversion", OnlyInt: true},
		&core.NumberField{Name: "cpu_count", OnlyInt: true},
		&core.NumberField{Name: "memory_bytes", OnlyInt: true},
		&core.NumberField{Name: "allocatable_cpu"},
		&core.NumberField{Name: "allocatable_memory", OnlyInt: true},
		&core.TextField{Name: "instance_subnet"},
		&core.TextField{Name: "private_address"},
		&core.JSONField{Name: "labels"},
		&core.DateField{Name: "last_heartbeat"},
		&core.NumberField{Name: "applied_revision", OnlyInt: true},
	)
	runners.AddIndex("idx_runners_name", true, "name", "")
	// Runners log in with name and the secret issued at registration; they have no email.
	runners.PasswordAuth.IdentityFields = []string{"name"}
	if f, ok := runners.Fields.GetByName("email").(*core.EmailField); ok {
		f.Required = false
	}
	if err := save(runners); err != nil {
		return err
	}

	tokens := core.NewBaseCollection("pool_join_tokens")
	tokens.Fields.Add(
		rel("pool", "runner_pools", true, 1, true),
		&core.TextField{Name: "token_hash", Required: true, Hidden: true},
		&core.TextField{Name: "note"},
		&core.DateField{Name: "expires_at"},
		rel("used_by", "runners", false, 1, false),
	)
	addTimestamps(tokens)
	tokens.AddIndex("idx_pool_join_tokens_hash", true, "token_hash", "")
	if err := save(tokens); err != nil {
		return err
	}

	edges := core.NewBaseCollection("edges")
	edges.Fields.Add(
		&core.TextField{Name: "name", Required: true, Max: 63, Pattern: DNSLabel},
		&core.URLField{Name: "admin_url", Required: true},
		&core.TextField{Name: "server_cert_fingerprint"},
		&core.TextField{Name: "client_key_ref", Hidden: true},
		&core.JSONField{Name: "admin_block"},
		&core.NumberField{Name: "applied_revision", OnlyInt: true},
		&core.DateField{Name: "last_contact"},
		&core.TextField{Name: "last_error"},
		&core.TextField{Name: "private_address"},
	)
	addTimestamps(edges)
	edges.AddIndex("idx_edges_name", true, "name", "")
	if err := save(edges); err != nil {
		return err
	}

	config := core.NewBaseCollection("platform_config")
	config.Fields.Add(
		&core.TextField{Name: "key", Required: true, Max: 128, Pattern: `^[a-z0-9_.]+$`},
		&core.TextField{Name: "scope", Required: true, Pattern: `^(global|runner:[a-z0-9]+)$`},
		&core.JSONField{Name: "value"},
		&core.JSONField{Name: "schema"},
		&core.NumberField{Name: "version", OnlyInt: true},
	)
	addTimestamps(config)
	config.AddIndex("idx_platform_config_key_scope", true, "key, scope", "")
	if err := save(config); err != nil {
		return err
	}

	runtimes := core.NewBaseCollection("runtimes")
	runtimes.ListRule = types.Pointer(usersOnly + ` && enabled = true`)
	runtimes.ViewRule = runtimes.ListRule
	runtimes.Fields.Add(
		&core.TextField{Name: "name", Required: true, Max: 63, Pattern: DNSLabel},
		&core.JSONField{Name: "base_packages", Required: true},
		&core.JSONField{Name: "packages"},
		&core.JSONField{Name: "files"},
		&core.JSONField{Name: "setup_commands"},
		&core.JSONField{Name: "envs"},
		&core.JSONField{Name: "smoke_tests"},
		rel("pools", "runner_pools", false, 99, false),
		&core.SelectField{Name: "audit_policy", MaxSelect: 1, Values: []string{"warn", "fail"}},
		&core.BoolField{Name: "enabled"},
		&core.TextField{Name: "definition_hash"},
	)
	addTimestamps(runtimes)
	runtimes.AddIndex("idx_runtimes_name", true, "name", "")
	if err := save(runtimes); err != nil {
		return err
	}

	versions := core.NewBaseCollection("runtime_versions")
	versions.Fields.Add(
		rel("runtime", "runtimes", true, 1, false),
		rel("pool", "runner_pools", true, 1, false),
		&core.NumberField{Name: "version", Required: true, OnlyInt: true, Min: types.Pointer(1.0)},
		&core.TextField{Name: "definition_hash"},
		&core.SelectField{Name: "status", Required: true, MaxSelect: 1, Values: []string{"queued", "building", "ready", "failed", "retired"}},
		&core.TextField{Name: "snapshot"},
		&core.TextField{Name: "freebsd_version"},
		&core.NumberField{Name: "osversion", OnlyInt: true},
		&core.JSONField{Name: "packages"},
		&core.NumberField{Name: "size_bytes", OnlyInt: true},
		&core.JSONField{Name: "audit"},
		&core.TextField{Name: "build_log"},
		rel("built_by", "runners", false, 1, false),
		&core.DateField{Name: "built_at"},
	)
	addTimestamps(versions)
	versions.AddIndex("idx_runtime_versions_unique", true, "runtime, pool, version", "")
	if err := save(versions); err != nil {
		return err
	}

	// ---- tenancy ----

	namespaces := core.NewBaseCollection("namespaces")
	namespaces.ListRule = types.Pointer(`readers.id ?= @request.auth.id`)
	namespaces.ViewRule = namespaces.ListRule
	namespaces.CreateRule = types.Pointer(usersOnly + ` && @request.body.kind = "shared"`)
	namespaces.UpdateRule = types.Pointer(`admins.id ?= @request.auth.id && @request.body.kind:isset = false && @request.body.slug:isset = false && @request.body.personal_for:isset = false`)
	namespaces.DeleteRule = types.Pointer(`admins.id ?= @request.auth.id && kind = "shared"`)
	namespaces.Fields.Add(
		&core.TextField{Name: "slug", Required: true, Max: 63, Pattern: DNSLabel},
		&core.TextField{Name: "display_name", Max: 255},
		&core.SelectField{Name: "kind", Required: true, MaxSelect: 1, Values: []string{"personal", "shared", "system"}},
		rel("personal_for", "users", false, 1, false),
		&core.JSONField{Name: "quota"},
		// Maintained by a hook from namespace_members; used by access rules.
		rel("readers", "users", false, 9999, false),
		rel("writers", "users", false, 9999, false),
		rel("admins", "users", false, 9999, false),
	)
	addTimestamps(namespaces)
	namespaces.AddIndex("idx_namespaces_slug", true, "slug", "")
	namespaces.AddIndex("idx_namespaces_personal_for", true, "personal_for", "personal_for != ''")
	if err := save(namespaces); err != nil {
		return err
	}

	members := core.NewBaseCollection("namespace_members")
	members.ListRule = types.Pointer(readerRule)
	members.ViewRule = members.ListRule
	members.CreateRule = types.Pointer(`namespace.admins.id ?= @request.auth.id && namespace.kind = "shared"`)
	members.UpdateRule = members.CreateRule
	members.DeleteRule = members.CreateRule
	members.Fields.Add(
		rel("namespace", "namespaces", true, 1, true),
		rel("user", "users", true, 1, true),
		&core.SelectField{Name: "role", Required: true, MaxSelect: 1, Values: []string{"owner", "admin", "developer", "viewer"}},
	)
	addTimestamps(members)
	members.AddIndex("idx_namespace_members_unique", true, "namespace, user", "")
	if err := save(members); err != nil {
		return err
	}

	// ---- services and deploys ----

	services := core.NewBaseCollection("services")
	tenantRules(services, true)
	services.Fields.Add(
		rel("namespace", "namespaces", true, 1, false),
		&core.TextField{Name: "name", Required: true, Max: 63, Pattern: DNSLabel},
		&core.SelectField{Name: "type", Required: true, MaxSelect: 1, Values: []string{"web", "worker", "cron"}},
		&core.TextField{Name: "cron_schedule"},
		// Text, not URL: git remotes include scp-like forms (git@host:path). Checked by a hook.
		&core.TextField{Name: "repo_url", Required: true, Max: 2048},
		&core.TextField{Name: "ref"},
		&core.TextField{Name: "root_dir"},
		rel("runtime", "runtimes", true, 1, false),
		&core.TextField{Name: "entrypoint", Required: true},
		&core.NumberField{Name: "port", OnlyInt: true, Min: types.Pointer(1.0), Max: types.Pointer(65535.0)},
		&core.TextField{Name: "health_path"},
		rel("tier", "tiers", true, 1, false),
		&core.NumberField{Name: "count", OnlyInt: true, Min: types.Pointer(0.0)},
		&core.BoolField{Name: "autostart"},
		&core.SelectField{Name: "reload_policy", MaxSelect: 1, Values: []string{"signal", "http", "restart", "none"}},
	)
	addTimestamps(services)
	services.AddIndex("idx_services_name", true, "name", "")
	if err := save(services); err != nil {
		return err
	}

	serviceConfig := core.NewBaseCollection("service_config")
	tenantRules(serviceConfig, true)
	serviceConfig.Fields.Add(
		rel("service", "services", true, 1, true),
		rel("namespace", "namespaces", true, 1, false),
		&core.NumberField{Name: "version", OnlyInt: true},
		&core.JSONField{Name: "values"},
		&core.JSONField{Name: "files"},
	)
	addTimestamps(serviceConfig)
	serviceConfig.AddIndex("idx_service_config_service", true, "service", "")
	if err := save(serviceConfig); err != nil {
		return err
	}

	// Writes go through an encrypting endpoint (not built yet), never the collection API.
	secrets := core.NewBaseCollection("secrets")
	tenantRules(secrets, false)
	secrets.Fields.Add(
		rel("namespace", "namespaces", true, 1, false),
		rel("service", "services", true, 1, true),
		&core.TextField{Name: "name", Required: true, Max: 128, Pattern: `^[A-Za-z0-9_.-]+$`},
		&core.TextField{Name: "ciphertext", Hidden: true},
		&core.TextField{Name: "key_id", Hidden: true},
		&core.NumberField{Name: "version", OnlyInt: true},
	)
	addTimestamps(secrets)
	secrets.AddIndex("idx_secrets_service_name", true, "service, name", "")
	if err := save(secrets); err != nil {
		return err
	}

	releases := core.NewBaseCollection("releases")
	tenantRules(releases, false)
	releases.Fields.Add(
		rel("service", "services", true, 1, true),
		rel("namespace", "namespaces", true, 1, false),
		&core.NumberField{Name: "version", OnlyInt: true},
		&core.TextField{Name: "ref"},
		&core.TextField{Name: "commit_sha"},
		rel("runtime_version", "runtime_versions", false, 1, false),
		&core.TextField{Name: "entrypoint"},
		&core.NumberField{Name: "port", OnlyInt: true},
		&core.SelectField{Name: "status", Required: true, MaxSelect: 1, Values: []string{"queued", "checking_out", "ready", "failed"}},
		rel("runner", "runners", false, 1, false),
		&core.TextField{Name: "error"},
		&core.DateField{Name: "checked_out_at"},
	)
	addTimestamps(releases)
	if err := save(releases); err != nil {
		return err
	}

	deployments := core.NewBaseCollection("deployments")
	tenantRules(deployments, false)
	deployments.Fields.Add(
		rel("service", "services", true, 1, true),
		rel("namespace", "namespaces", true, 1, false),
		rel("release", "releases", false, 1, false),
		rel("from_release", "releases", false, 1, false),
		&core.SelectField{Name: "kind", Required: true, MaxSelect: 1, Values: []string{"deploy", "upgrade", "tier_change"}},
		&core.SelectField{Name: "status", Required: true, MaxSelect: 1, Values: []string{"pending", "checking_out", "rolling_out", "succeeded", "failed"}},
		&core.JSONField{Name: "events"},
		rel("created_by", "users", false, 1, false),
	)
	addTimestamps(deployments)
	if err := save(deployments); err != nil {
		return err
	}

	instances := core.NewBaseCollection("instances")
	tenantRules(instances, false)
	instances.Fields.Add(
		rel("service", "services", true, 1, true),
		rel("release", "releases", false, 1, false),
		rel("namespace", "namespaces", true, 1, false),
		rel("runner", "runners", false, 1, false),
		&core.NumberField{Name: "slot", OnlyInt: true, Min: types.Pointer(0.0)},
		rel("tier", "tiers", true, 1, false),
		&core.JSONField{Name: "placed_resources"},
		&core.SelectField{Name: "desired_state", Required: true, MaxSelect: 1, Values: []string{"running", "stopped"}},
		&core.SelectField{Name: "actual_state", MaxSelect: 1, Values: []string{"pending", "starting", "running", "stopping", "stopped", "failed"}},
		&core.TextField{Name: "ip"},
		&core.NumberField{Name: "port", OnlyInt: true},
		&core.DateField{Name: "ready_at"},
		&core.NumberField{Name: "restarts", OnlyInt: true},
		&core.TextField{Name: "last_exit_reason"},
	)
	addTimestamps(instances)
	instances.AddIndex("idx_instances_runner", false, "runner", "")
	if err := save(instances); err != nil {
		return err
	}

	// One global revision, bumped in the same transaction as every config change.
	_, err = app.DB().NewQuery(`CREATE TABLE angel_revision (id INTEGER PRIMARY KEY CHECK (id = 1), value INTEGER NOT NULL)`).Execute()
	if err != nil {
		return err
	}
	_, err = app.DB().NewQuery(`INSERT INTO angel_revision (id, value) VALUES (1, 1)`).Execute()
	return err
}

func down(app core.App) error {
	if _, err := app.DB().NewQuery(`DROP TABLE IF EXISTS angel_revision`).Execute(); err != nil {
		return err
	}
	for _, name := range v0Collections {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			continue
		}
		if err := app.Delete(c); err != nil {
			return err
		}
	}
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	users.RemoveIndex("idx_users_handle")
	users.Fields.RemoveByName("handle")
	return app.Save(users)
}

// tenantRules scopes a collection to its namespace: readers read, writers write.
// Collections whose writes go through backend endpoints get read rules only.
func tenantRules(c *core.Collection, userWritable bool) {
	c.ListRule = types.Pointer(readerRule)
	c.ViewRule = types.Pointer(readerRule)
	if userWritable {
		c.CreateRule = types.Pointer(writerRule)
		c.UpdateRule = types.Pointer(writerRule)
		c.DeleteRule = types.Pointer(writerRule)
	}
}

func addTimestamps(c *core.Collection) {
	c.Fields.Add(
		&core.AutodateField{Name: "created", OnCreate: true},
		&core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true},
	)
}
