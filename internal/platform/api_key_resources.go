package platform

import (
	"net/http"
	"slices"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

var apiKeyCreateFields = map[string][]string{
	"services": {"namespace", "name", "type", "runtime", "tier", "entrypoint", "repo_url", "git_secret", "ref", "root_dir", "build_script", "compiled", "target_binary", "source_filename", "source_code", "port", "additional_ports", "edge_configs", "network", "cell_count", "desired_state", "stay_current"},
	"networks": {"namespace", "name", "ip_range"},
	"volumes":  {"namespace", "name", "pool", "size_mb", "service", "mount_path", "s3", "public"},
}

var apiKeyUpdateFields = map[string][]string{
	"namespaces":        {"avatar"},
	"services":          {"type", "tier", "entrypoint", "repo_url", "git_secret", "ref", "root_dir", "build_script", "compiled", "target_binary", "source_filename", "source_code", "port", "additional_ports", "edge_configs", "network", "cell_count", "desired_state", "stay_current"},
	"volumes":           {"size_mb", "service", "mount_path", "s3", "public"},
	"namespace_members": {"role"},
}

// apiKeyDeleteCollections are the record collections a delete key can remove records from.
var apiKeyDeleteCollections = []string{"services", "networks", "volumes", "namespace_members"}

func authorizeResourceKey(e *core.RequestEvent, permission string, ns *core.Record, ownerID string) error {
	// The volume file explorer reads and writes file contents; keys never reach it.
	if strings.Contains(e.Request.Pattern, " /api/volumes/{id}/files") {
		return e.ForbiddenError("The volume file explorer does not accept API keys.", nil)
	}
	// The existing handlers still enforce the caller's role and validate child IDs.
	// This allowlist adds the key's namespace boundary before running those handlers.
	switch e.Request.Pattern {
	case "GET /api/platform/models":
		return nil
	case "GET /api/namespaces/{id}/members",
		"GET /api/namespaces/{id}/secrets",
		"GET /api/namespaces/{id}/scheduled-jobs",
		"GET /api/namespaces/{id}/scheduled-jobs/{job}",
		"GET /api/namespaces/{id}/scheduled-jobs/{job}/runs":
		return apiKeyScopedResource(e, ns.Id, "namespaces", e.Request.PathValue("id"))
	case "GET /api/services/{id}/env",
		"GET /api/services/{id}/traffic-configs",
		"GET /api/services/{id}/webhooks",
		"GET /api/services/{id}/webhooks/{webhook}/deliveries":
		return apiKeyScopedResource(e, ns.Id, "services", e.Request.PathValue("id"))
	case "GET /api/volumes/{id}/snapshots":
		return apiKeyScopedResource(e, ns.Id, "volumes", e.Request.PathValue("id"))
	}

	if !hasNamespaceAccess(e.App, ns, ownerID, "writers") {
		return e.ForbiddenError("This key's owner needs write access to manage resources.", nil)
	}
	if e.Request.Method == http.MethodDelete {
		if permission != "delete" {
			return e.ForbiddenError("This API key cannot delete resources.", nil)
		}
		return authorizeDeleteKey(e, ns.Id)
	}

	switch e.Request.Pattern {
	case "POST /api/collections/{collection}/records",
		"PATCH /api/collections/{collection}/records/{id}":
		collection, err := e.App.FindCachedCollectionByNameOrId(e.Request.PathValue("collection"))
		if err != nil {
			return e.NotFoundError("Collection not found.", nil)
		}
		if len(e.Request.URL.Query()) != 0 {
			return e.BadRequestError("API key record writes do not accept query parameters.", nil)
		}
		if e.Request.Method == http.MethodPost && apiKeyCreateFields[collection.Name] != nil {
			return nil // Check the submitted namespace on PocketBase's loaded record.
		}
		if e.Request.Method == http.MethodPatch && apiKeyUpdateFields[collection.Name] != nil {
			return apiKeyScopedResource(e, ns.Id, collection.Name, e.Request.PathValue("id"))
		}
	case "POST /api/namespaces/{id}/members",
		"POST /api/namespaces/{id}/secrets", "PATCH /api/namespaces/{id}/secrets/{secret}",
		"POST /api/namespaces/{id}/scheduled-jobs", "PUT /api/namespaces/{id}/scheduled-jobs/{job}":
		return apiKeyScopedResource(e, ns.Id, "namespaces", e.Request.PathValue("id"))
	case "POST /api/services/{id}/branches",
		"PUT /api/services/{id}/env",
		"POST /api/services/{id}/domains",
		"PUT /api/services/{id}/domains/{domain}/verification",
		"PUT /api/services/{id}/domains/{domain}/redirect",
		"PUT /api/services/{id}/domains/{domain}/certificate",
		"POST /api/services/{id}/domains/{domain}/check",
		"POST /api/services/{id}/routes",
		"POST /api/services/{id}/webhooks",
		"PATCH /api/services/{id}/webhooks/{webhook}",
		"POST /api/services/{id}/webhooks/{webhook}/rotate":
		return apiKeyScopedResource(e, ns.Id, "services", e.Request.PathValue("id"))
	case "POST /api/volumes/{id}/snapshots",
		"POST /api/volumes/{id}/snapshots/{snapshot}/restore":
		return apiKeyScopedResource(e, ns.Id, "volumes", e.Request.PathValue("id"))
	}
	return e.ForbiddenError("This endpoint does not accept API keys.", nil)
}

func authorizeDeleteKey(e *core.RequestEvent, namespace string) error {
	switch e.Request.Pattern {
	case "DELETE /api/collections/{collection}/records/{id}":
		collection, err := e.App.FindCachedCollectionByNameOrId(e.Request.PathValue("collection"))
		if err != nil {
			return e.NotFoundError("Collection not found.", nil)
		}
		if len(e.Request.URL.Query()) != 0 {
			return e.BadRequestError("API key record deletes do not accept query parameters.", nil)
		}
		if slices.Contains(apiKeyDeleteCollections, collection.Name) {
			return apiKeyScopedResource(e, namespace, collection.Name, e.Request.PathValue("id"))
		}
	case "DELETE /api/namespaces/{id}/secrets/{secret}",
		"DELETE /api/namespaces/{id}/scheduled-jobs/{job}":
		return apiKeyScopedResource(e, namespace, "namespaces", e.Request.PathValue("id"))
	case "DELETE /api/services/{id}/domains/{domain}",
		"DELETE /api/services/{id}/domains/{domain}/certificate",
		"DELETE /api/services/{id}/routes/{route}",
		"DELETE /api/services/{id}/webhooks/{webhook}":
		return apiKeyScopedResource(e, namespace, "services", e.Request.PathValue("id"))
	case "DELETE /api/volumes/{id}/snapshots/{snapshot}":
		return apiKeyScopedResource(e, namespace, "volumes", e.Request.PathValue("id"))
	}
	return e.ForbiddenError("This endpoint does not accept API keys.", nil)
}

func apiKeyScopedResource(e *core.RequestEvent, namespace, collection, id string) error {
	if collection == "namespaces" {
		if id == namespace {
			return nil
		}
	} else {
		record, err := e.App.FindRecordById(collection, id)
		if err == nil && record.GetString("namespace") == namespace {
			return nil
		}
	}
	return e.NotFoundError("Resource not found.", nil)
}

func checkAPIKeyRecordWrite(e *core.RecordRequestEvent) error {
	namespace, ok := e.Get(apiKeyNamespace).(string)
	if !ok {
		return e.Next()
	}
	collection := e.Record.Collection().Name
	field := "namespace"
	if collection == "namespaces" {
		field = "id"
	}
	if e.Record.GetString(field) != namespace || (!e.Record.IsNew() && e.Record.Original().GetString(field) != namespace) {
		return e.NotFoundError("Resource not found.", nil)
	}

	fields := apiKeyUpdateFields[collection]
	if e.Record.IsNew() {
		fields = apiKeyCreateFields[collection]
	}
	info, err := e.RequestInfo()
	if err != nil {
		return e.BadRequestError("Invalid record body.", nil)
	}
	submitted := make([]string, 0, len(info.Body))
	for field := range info.Body {
		submitted = append(submitted, field)
	}
	// PocketBase keeps uploaded files out of the parsed body.
	if form := e.Request.MultipartForm; form != nil {
		for field := range form.File {
			submitted = append(submitted, strings.Trim(field, "+-"))
		}
	}
	for _, field := range submitted {
		if !slices.Contains(fields, field) {
			return e.BadRequestError("This field cannot be written with an API key: "+field+".", nil)
		}
	}
	return e.Next()
}
