package platform

import (
	"fmt"
	"net/http"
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
}

var serviceUpdateFields = []string{"type", "tier", "entrypoint", "repo_url", "git_secret", "ref", "root_dir", "build_script", "compiled", "target_binary", "source_filename", "source_code", "port", "additional_ports", "edge_configs", "network", "cell_count", "desired_state", "stay_current"}

var volumeUpdateFields = []string{"size_mb", "service", "mount_path", "s3", "public"}

var collectionPolicies = map[string]collectionAccess{
	// A key never creates or deletes a namespace. It can change a shared namespace's picture.
	"namespaces":  {namespaceField: "id", read: true, update: []string{"avatar"}},
	"services":    {namespaceField: "namespace", read: true, create: append([]string{"namespace", "name", "runtime"}, serviceUpdateFields...), update: serviceUpdateFields, delete: true},
	"releases":    {namespaceField: "namespace", read: true},
	"deployments": {namespaceField: "namespace", read: true},
	"networks":    {namespaceField: "namespace", read: true, create: []string{"namespace", "name", "ip_range"}, delete: true},
	"volumes":     {namespaceField: "namespace", read: true, create: append([]string{"namespace", "name", "pool"}, volumeUpdateFields...), update: volumeUpdateFields, delete: true},
	// Members are added by handle through POST /api/namespaces/{id}/members.
	"namespace_members": {namespaceField: "namespace", read: true, update: []string{"role"}, delete: true},
	// Domains and path routes change through their service routes.
	"domains":        {namespaceField: "namespace", read: true},
	"service_routes": {namespaceField: "namespace", read: true},
}

// keyClosedCollections are collections API keys never reach through the records API, either
// because they hold credentials or platform internals, or because a custom route manages them.
var keyClosedCollections = []string{
	"_authOrigins", "_externalAuths", "_mfas", "_otps", "_superusers", "users", "api_keys",
	"activity_events", "backup_connections", "cells", "credit_codes", "credit_redemptions",
	"domain_targets", "edge_configs", "edges", "env_vars", "kproxy_assets", "platform_config",
	"pool_join_tokens", "runner_pools", "runners", "runtime_versions", "runtimes",
	"scheduled_job_runs", "scheduled_jobs", "secrets", "service_operation_runs", "tier_groups",
	"tiers", "volume_backups", "volume_snapshots", "webhook_deliveries", "webhooks",
}

func isRecordRoute(pattern string) bool {
	_, path, _ := strings.Cut(pattern, " ")
	return path == "/api/collections/{collection}/records" || path == "/api/collections/{collection}/records/{id}"
}

// authorizeKeyRecords checks an API key's records API request against the collection's
// declaration. Lists are filtered to the key's namespace; single records must belong to it.
func authorizeKeyRecords(e *core.RequestEvent, key *core.Record) error {
	collection, err := e.App.FindCachedCollectionByNameOrId(e.Request.PathValue("collection"))
	if err != nil {
		return e.NotFoundError("Collection not found.", nil)
	}
	policy, ok := collectionPolicies[collection.Name]
	if !ok {
		return e.ForbiddenError("This collection does not accept API keys.", nil)
	}
	namespace := key.GetString("namespace")
	level := key.GetString("level")
	id := e.Request.PathValue("id")
	query := e.Request.URL.Query()

	switch e.Request.Method {
	case http.MethodGet, http.MethodHead:
		if !policy.read {
			return e.ForbiddenError("This collection does not accept API keys.", nil)
		}
		for param := range query {
			// Arbitrary filters, sorts and expansions can traverse relations outside the namespace.
			if id != "" || (param != "page" && param != "perPage" && param != "skipTotal") {
				return e.BadRequestError("API key record reads support only list pagination parameters.", nil)
			}
		}
		if id == "" {
			query.Set("filter", fmt.Sprintf("%s = %q", policy.namespaceField, namespace))
			query.Set("sort", "id")
			e.Request.URL.RawQuery = query.Encode()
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
			if submitted, _ := info.Body[policy.namespaceField].(string); submitted != namespace {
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
	if err != nil || record.GetString(policy.namespaceField) != namespace {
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

// checkKeyRecordWrite keeps an API key's created or updated record in its namespace and
// limits the submitted fields, including uploaded files, to the collection's declaration.
func checkKeyRecordWrite(e *core.RecordRequestEvent) error {
	if !isAPIKey(e.Auth) {
		return e.Next()
	}
	namespace := e.Auth.GetString("namespace")
	policy, ok := collectionPolicies[e.Record.Collection().Name]
	if !ok {
		return e.ForbiddenError("This collection does not accept API keys.", nil)
	}
	field := policy.namespaceField
	if e.Record.GetString(field) != namespace || (!e.Record.IsNew() && e.Record.Original().GetString(field) != namespace) {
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
