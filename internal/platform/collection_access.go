package platform

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
)

// Every collection declares what an API key may do with it through the records API. Users
// keep the collection rules. Keys are checked here and in the rules: the rules bound a key
// to its namespace and level, and these declarations add the operations and writable fields.
// A collection must have a declaration or be listed in keyClosedCollections; see
// access_test.go.

type collectionAccess struct {
	// namespaceField holds a record's namespace: "namespace", or "id" for namespaces.
	namespaceField string
	read           bool
	// create and update list the fields a key may submit. nil refuses the operation.
	create []string
	update []string
	delete bool
	// expand maps each relation a key may expand on reads, one level deep, to the field
	// that names the related record. Expanded records carry only their id and that field,
	// and PocketBase still applies each related collection's view rule.
	expand map[string]string
}

var serviceUpdateFields = []string{"type", "tier", "runtime", "entrypoint", "repo_url", "git_secret", "ref", "root_dir", "build_script", "compiled", "target_binary", "source_filename", "source_code", "port", "additional_ports", "edge_configs", "network", "cell_count", "ondemand", "desired_state", "stay_current", "git_provider", "git_installation", "git_repo_id", "auto_deploy"}

var volumeUpdateFields = []string{"size_mb", "service", "mount_path", "s3", "public"}

var collectionPolicies = map[string]collectionAccess{
	// A key never creates or deletes a namespace. It can change a shared namespace's picture.
	"namespaces": {namespaceField: "id", read: true, update: []string{"avatar"}},
	"services": {namespaceField: "namespace", read: true, create: append([]string{"namespace", "name", "runtime"}, serviceUpdateFields...), update: serviceUpdateFields, delete: true,
		expand: map[string]string{"runtime": "name", "tier": "name", "release": "version", "network": "name", "edge_configs": "name", "git_secret": "name", "parent": "name"}},
	"releases":    {namespaceField: "namespace", read: true, expand: map[string]string{"service": "name", "runtime": "name"}},
	"deployments": {namespaceField: "namespace", read: true, expand: map[string]string{"service": "name", "release": "version", "from_release": "version"}},
	"networks":    {namespaceField: "namespace", read: true, create: []string{"namespace", "name", "ip_range", "region"}, delete: true},
	"pages": {namespaceField: "namespace", read: true, create: []string{"namespace", "name", "region", "volume", "spa", "enabled", "root"},
		update: []string{"volume", "spa", "enabled", "root"}, delete: true, expand: map[string]string{"volume": "name"}},
	"volumes": {namespaceField: "namespace", read: true, create: append([]string{"namespace", "name", "pool"}, volumeUpdateFields...), update: volumeUpdateFields, delete: true,
		expand: map[string]string{"service": "name"}},
	// Members are added by handle through POST /api/namespaces/{id}/members.
	"namespace_members": {namespaceField: "namespace", read: true, update: []string{"role"}, delete: true},
	// Domains and path routes change through their service routes.
	"domains":        {namespaceField: "namespace", read: true, expand: map[string]string{"service": "name", "page": "name"}},
	"service_routes": {namespaceField: "namespace", read: true, expand: map[string]string{"service": "name", "target": "name"}},
}

// keyClosedCollections are collections API keys never reach through the records API, either
// because they hold credentials or platform internals, or because a custom route manages them.
var keyClosedCollections = []string{
	"_authOrigins", "_externalAuths", "_mfas", "_otps", "_superusers", "users", "api_keys",
	"activity_events", "backup_connections", "cells", "credit_codes", "credit_redemptions",
	"github_connections", "github_deliveries",
	"oauth_clients", "oauth_connections", "oauth_requests", "oauth_sessions", "oauth_tokens", "oauth_subjects", "oauth_signing_keys",
	"domain_targets", "edge_configs", "edges", "env_vars", "kproxy_assets", "platform_config", "regions",
	"pool_join_tokens", "runner_pools", "runners", "runtime_versions", "runtimes",
	"scheduled_job_runs", "scheduled_jobs", "secrets", "service_operation_runs", "service_templates", "tier_groups",
	"tiers", "volume_backups", "volume_snapshots", "webhook_deliveries", "webhooks",
}

// recordIDPattern matches a PocketBase record ID.
var recordIDPattern = regexp.MustCompile(`^[a-z0-9]{15}$`)

func isRecordRoute(pattern string) bool {
	_, path, _ := strings.Cut(pattern, " ")
	return path == "/api/collections/{collection}/records" || path == "/api/collections/{collection}/records/{id}"
}

// authorizeKeyRecords checks an API key's records API request against the collection's
// declaration. Lists are filtered to the namespace query parameter or a namespace key's own
// namespace; a user key's unfiltered list spans its namespaces, bounded by the collection
// rules. Single records must belong to a namespace the key can read.
func authorizeKeyRecords(e *core.RequestEvent, key *core.Record) error {
	collection, err := e.App.FindCachedCollectionByNameOrId(e.Request.PathValue("collection"))
	if err != nil {
		return e.NotFoundError("Collection not found.", nil)
	}
	policy, ok := collectionPolicies[collection.Name]
	if !ok {
		return e.ForbiddenError("This collection does not accept API keys.", nil)
	}
	level := key.GetString("level")
	readable := func(namespaceID string) bool { return canAccessID(e.App, key, namespaceID, "readers") }
	id := e.Request.PathValue("id")
	query := e.Request.URL.Query()

	switch e.Request.Method {
	case http.MethodGet, http.MethodHead:
		if !policy.read {
			return e.ForbiddenError("This collection does not accept API keys.", nil)
		}
		var expanded []string
		for param, values := range query {
			switch {
			case param == "fields":
				// fields only trims the response; expanded fields are set below.
			case param == "expand":
				// Arbitrary expansions could traverse relations outside the namespace, so a
				// key may expand only the collection's declared relations, one level deep.
				for _, value := range values {
					for _, field := range strings.Split(value, ",") {
						field = strings.TrimSpace(field)
						if _, ok := policy.expand[field]; !ok {
							return e.BadRequestError("API keys can't expand "+field+" on this collection.", nil)
						}
						if !slices.Contains(expanded, field) {
							expanded = append(expanded, field)
						}
					}
				}
			case id == "" && (param == "page" || param == "perPage" || param == "skipTotal"):
			case id == "" && param == "namespace" && len(values) == 1:
			case id == "" && param == "service" && len(values) == 1 && collection.Fields.GetByName("service") != nil && recordIDPattern.MatchString(values[0]):
				// Narrows a list to one service's records, such as its releases. It is an
				// equality on the record's own field, so it can't reach other namespaces.
			default:
				// Filters and sorts can traverse relations outside the namespace.
				return e.BadRequestError("API key record reads support only pagination, expand, and fields parameters.", nil)
			}
		}
		if len(expanded) != 0 {
			// An expanded record shows only its ID and name, whatever fields were asked for.
			var fields []string
			for _, value := range query["fields"] {
				for _, field := range strings.Split(value, ",") {
					if field = strings.TrimSpace(field); field != "" && field != "expand" && !strings.HasPrefix(field, "expand.") {
						fields = append(fields, field)
					}
				}
			}
			if len(fields) == 0 {
				fields = []string{"*"}
			}
			slices.Sort(expanded)
			for _, relation := range expanded {
				fields = append(fields, "expand."+relation+".id", "expand."+relation+"."+policy.expand[relation])
			}
			query.Set("fields", strings.Join(fields, ","))
		}
		if id == "" {
			target := query.Get("namespace")
			query.Del("namespace")
			service := query.Get("service")
			query.Del("service")
			switch {
			case target != "" && !readable(target):
				return e.NotFoundError("Namespace not found.", nil)
			case target == "" && !isUserKey(key):
				target = key.GetString("namespace")
			}
			var filters []string
			if target != "" {
				filters = append(filters, fmt.Sprintf("%s = %q", policy.namespaceField, target))
			}
			if service != "" {
				filters = append(filters, fmt.Sprintf("service = %q", service))
			}
			if len(filters) != 0 {
				query.Set("filter", strings.Join(filters, " && "))
			}
			query.Set("sort", "id")
		}
		e.Request.URL.RawQuery = query.Encode()
		if id == "" {
			return nil
		}
	case http.MethodPost, http.MethodPatch:
		fields := policy.create
		if e.Request.Method == http.MethodPatch {
			fields = policy.update
		}
		if fields == nil {
			return e.ForbiddenError("This collection does not accept this change from API keys.", nil)
		}
		if !levelCovers(level, levelWrite) {
			return e.ForbiddenError(levelMessage(levelWrite), nil)
		}
		if len(query) != 0 {
			return e.BadRequestError("API key record writes do not accept query parameters.", nil)
		}
		if id == "" {
			// PocketBase checks the create rule before request hooks, so refuse another
			// namespace here. checkKeyRecordWrite checks the loaded record again.
			info, err := e.RequestInfo()
			if err != nil {
				return e.BadRequestError("Invalid record body.", nil)
			}
			if submitted, _ := info.Body[policy.namespaceField].(string); !readable(submitted) {
				return e.NotFoundError("Namespace not found.", nil)
			}
			return nil
		}
	case http.MethodDelete:
		if !policy.delete {
			return e.ForbiddenError("This collection does not accept deletes from API keys.", nil)
		}
		if !levelCovers(level, levelDelete) {
			return e.ForbiddenError(levelMessage(levelDelete), nil)
		}
		if len(query) != 0 {
			return e.BadRequestError("API key record deletes do not accept query parameters.", nil)
		}
	default:
		return e.ForbiddenError("This endpoint does not accept API keys.", nil)
	}
	record, err := e.App.FindRecordById(collection, id)
	if err != nil || !readable(record.GetString(policy.namespaceField)) {
		return e.NotFoundError("Record not found.", nil)
	}
	return nil
}

func bindKeyRecordWrites(app core.App) {
	collections := make([]string, 0, len(collectionPolicies))
	for name, policy := range collectionPolicies {
		if policy.create != nil || policy.update != nil {
			collections = append(collections, name)
		}
	}
	guard := &hook.Handler[*core.RecordRequestEvent]{Priority: -100, Func: checkKeyRecordWrite}
	app.OnRecordCreateRequest(collections...).Bind(guard)
	app.OnRecordUpdateRequest(collections...).Bind(guard)
}

// checkKeyRecordWrite keeps an API key's created or updated record in a namespace it covers
// and limits the submitted fields, including uploaded files, to the collection's declaration.
// The collection rules check the user key's role.
func checkKeyRecordWrite(e *core.RecordRequestEvent) error {
	if !isAPIKey(e.Auth) {
		return e.Next()
	}
	policy, ok := collectionPolicies[e.Record.Collection().Name]
	if !ok {
		return e.ForbiddenError("This collection does not accept API keys.", nil)
	}
	field := policy.namespaceField
	if !keyReaches(e.Auth, e.Record.GetString(field)) || (!e.Record.IsNew() && !keyReaches(e.Auth, e.Record.Original().GetString(field))) {
		return e.NotFoundError("Resource not found.", nil)
	}
	fields := policy.update
	if e.Record.IsNew() {
		fields = policy.create
	}
	info, err := e.RequestInfo()
	if err != nil {
		return e.BadRequestError("Invalid record body.", nil)
	}
	submitted := make([]string, 0, len(info.Body))
	for name := range info.Body {
		submitted = append(submitted, name)
	}
	// PocketBase keeps uploaded files out of the parsed body.
	if form := e.Request.MultipartForm; form != nil {
		for name := range form.File {
			submitted = append(submitted, strings.Trim(name, "+-"))
		}
	}
	for _, name := range submitted {
		if !slices.Contains(fields, name) {
			return e.BadRequestError("This field cannot be written with an API key: "+name+".", nil)
		}
	}
	return e.Next()
}
