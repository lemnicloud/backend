package platform

import (
	"fmt"
	"strconv"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// resolveKind says where a resolve request looks: the collection, the field that names a
// record, and the parent a record is named within (the namespace unless parent is set).
type resolveKind struct {
	collection string
	field      string
	// parent is "service" or "volume" for records named within one; its ref comes in the
	// query parameter of the same name.
	parent string
	// nocase matches the name without regard to case.
	nocase bool
}

var resolveKinds = map[string]resolveKind{
	"service":    {collection: "services", field: "name"},
	"volume":     {collection: "volumes", field: "name"},
	"network":    {collection: "networks", field: "name"},
	"page":       {collection: "pages", field: "name"},
	"secret":     {collection: "secrets", field: "name", nocase: true},
	"job":        {collection: "scheduled_jobs", field: "name"},
	"backup":     {collection: "backup_connections", field: "name"},
	"domain":     {collection: "domains", field: "hostname", nocase: true},
	"member":     {collection: "namespace_members"},
	"route":      {collection: "service_routes", field: "path", parent: "service"},
	"webhook":    {collection: "webhooks", field: "name", parent: "service"},
	"release":    {collection: "releases", parent: "service"},
	"deployment": {collection: "deployments", parent: "service"},
	"action-run": {collection: "service_operation_runs", parent: "service"},
	"snapshot":   {collection: "volume_snapshots", field: "name", parent: "volume"},
}

// resolve finds one record in a namespace by name, falling back to its ID, so clients can
// refer to every resource the way a person would. A name wins over an ID. Releases also take
// a version (v12 or 12) and deployments and action runs take latest. It reads only.
func (p *Platform) resolve(e *core.RequestEvent) error {
	ns, err := e.App.FindRecordById("namespaces", e.Request.PathValue("id"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "readers") {
		return e.NotFoundError("Namespace not found.", nil)
	}
	q := e.Request.URL.Query()
	kindName, ref := q.Get("kind"), strings.TrimSpace(q.Get("ref"))
	kind, ok := resolveKinds[kindName]
	if !ok {
		return e.BadRequestError("Unknown kind. Use one of: "+strings.Join(sortedKinds(), ", ")+".", nil)
	}
	if ref == "" || len(ref) > 2048 {
		return e.BadRequestError("Pass ref, the name or ID to look up.", nil)
	}
	scope := dbx.HashExp{"namespace": ns.Id}
	var parent *core.Record
	if kind.parent != "" {
		parentKind := resolveKinds[kind.parent]
		parentRef := strings.TrimSpace(q.Get(kind.parent))
		if parentRef == "" {
			return e.BadRequestError("Pass "+kind.parent+", the name or ID of the "+kind.parent+" it belongs to.", nil)
		}
		parent, err = findNamed(e.App, parentKind, dbx.HashExp{"namespace": ns.Id}, parentRef)
		if err != nil {
			return e.NotFoundError(fmt.Sprintf("No %s %q in this namespace.", kind.parent, parentRef), nil)
		}
		scope = dbx.HashExp{"namespace": ns.Id, kind.parent: parent.Id}
	}
	var record *core.Record
	switch kindName {
	case "member":
		record, err = findMember(e.App, ns.Id, ref)
	case "release":
		record, err = findRelease(e.App, scope, ref)
	case "deployment":
		record, err = findLatestOr(e.App, kind.collection, scope, ref, func(version int) (*core.Record, error) {
			rel, err := e.App.FindFirstRecordByFilter("releases", "service = {:s} && version = {:v}", dbx.Params{"s": parent.Id, "v": version})
			if err != nil {
				return nil, err
			}
			return e.App.FindFirstRecordByFilter("deployments", "release = {:r}", dbx.Params{"r": rel.Id})
		})
	case "action-run":
		record, err = findLatestOr(e.App, kind.collection, scope, ref, nil)
	case "route":
		record, err = findRoute(e.App, scope, ref)
	default:
		record, err = findNamed(e.App, kind, scope, ref)
	}
	if err != nil || record == nil {
		where := "in this namespace"
		if parent != nil {
			where = "on " + kind.parent + " " + strconv.Quote(q.Get(kind.parent))
		}
		return e.NotFoundError(fmt.Sprintf("No %s %q %s.", kindName, ref, where), nil)
	}
	out := map[string]any{"kind": kindName, "id": record.Id}
	if kind.field != "" {
		out["name"] = record.GetString(kind.field)
	}
	switch kindName {
	case "member":
		out["user"] = record.GetString("user")
		out["role"] = record.GetString("role")
	case "release":
		out["version"] = record.GetInt("version")
	}
	if parent != nil {
		out[kind.parent] = parent.Id
	}
	return e.JSON(200, out)
}

func sortedKinds() []string {
	return []string{"action-run", "backup", "deployment", "domain", "job", "member", "network", "release", "route", "secret", "service", "snapshot", "volume", "webhook"}
}

// findNamed matches the name first, then the ID, within scope.
func findNamed(app core.App, kind resolveKind, scope dbx.HashExp, ref string) (*core.Record, error) {
	var name dbx.Expression = dbx.HashExp{kind.field: ref}
	if kind.nocase {
		name = dbx.NewExp("LOWER(["+kind.field+"]) = {:ref}", dbx.Params{"ref": strings.ToLower(ref)})
	}
	if r, err := firstWhere(app, kind.collection, dbx.And(scope, name)); err == nil {
		return r, nil
	}
	return firstWhere(app, kind.collection, dbx.And(scope, dbx.HashExp{"id": ref}))
}

func firstWhere(app core.App, collection string, where dbx.Expression) (*core.Record, error) {
	records, err := app.FindAllRecords(collection, where)
	if err != nil {
		return nil, err
	}
	if len(records) != 1 {
		return nil, fmt.Errorf("%d matches", len(records))
	}
	return records[0], nil
}

// findMember takes a user handle or the member record's ID.
func findMember(app core.App, namespace, ref string) (*core.Record, error) {
	if user, err := app.FindFirstRecordByFilter("users", "handle = {:h}", dbx.Params{"h": strings.TrimPrefix(ref, "@")}); err == nil {
		if r, err := firstWhere(app, "namespace_members", dbx.HashExp{"namespace": namespace, "user": user.Id}); err == nil {
			return r, nil
		}
	}
	return firstWhere(app, "namespace_members", dbx.HashExp{"namespace": namespace, "id": ref})
}

// findRelease takes latest, a version (v12 or 12), or an ID.
func findRelease(app core.App, scope dbx.HashExp, ref string) (*core.Record, error) {
	if ref == "latest" {
		return latestWhere(app, "releases", scope, "version")
	}
	if version, ok := releaseVersion(ref); ok {
		where := dbx.HashExp{"version": version}
		for k, v := range scope {
			where[k] = v
		}
		if r, err := firstWhere(app, "releases", where); err == nil {
			return r, nil
		}
	}
	return firstWhere(app, "releases", dbx.And(scope, dbx.HashExp{"id": ref}))
}

func releaseVersion(ref string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimPrefix(strings.ToLower(ref), "v"))
	return n, err == nil && n > 0
}

// findLatestOr takes latest, a release version when byVersion is set, or an ID.
func findLatestOr(app core.App, collection string, scope dbx.HashExp, ref string, byVersion func(int) (*core.Record, error)) (*core.Record, error) {
	if ref == "latest" {
		return latestWhere(app, collection, scope, "created")
	}
	if version, ok := releaseVersion(ref); ok && byVersion != nil {
		if r, err := byVersion(version); err == nil {
			return r, nil
		}
	}
	return firstWhere(app, collection, dbx.And(scope, dbx.HashExp{"id": ref}))
}

func latestWhere(app core.App, collection string, where dbx.Expression, field string) (*core.Record, error) {
	var out []*core.Record
	err := app.RecordQuery(collection).AndWhere(where).OrderBy(field+" DESC", "id DESC").Limit(1).All(&out)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("none")
	}
	return out[0], nil
}

// findRoute takes a path or an ID. A path with both a prefix and an exact route is ambiguous.
func findRoute(app core.App, scope dbx.HashExp, ref string) (*core.Record, error) {
	records, err := app.FindAllRecords("service_routes", dbx.And(scope, dbx.HashExp{"path": ref}))
	if err == nil && len(records) == 1 {
		return records[0], nil
	}
	return firstWhere(app, "service_routes", dbx.And(scope, dbx.HashExp{"id": ref}))
}
