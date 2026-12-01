package platform

import (
	"net/http"
	"sort"
	"sync"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
)

// Every custom route declares who may call it when it is registered. A route either
// accepts users and API keys at an access level, accepts users only, or authenticates
// itself. Users keep their role checks in the handlers. API keys are checked here, against
// the route's level and namespace, before the handler runs. A route without a declaration
// can't be registered; see access_test.go.

type accessKind int

const (
	// accessKeyed routes accept users and API keys.
	accessKeyed accessKind = iota + 1
	// accessUserOnly routes accept signed-in users only.
	accessUserOnly
	// accessPublic routes authenticate themselves, such as signed webhooks and tickets.
	accessPublic
)

// namespaceScope finds the namespace a request targets. It returns "" when the target
// doesn't exist, which a key sees as not found.
type namespaceScope func(e *core.RequestEvent) string

type routeAccess struct {
	kind  accessKind
	level string
	// scope is nil for a global route, such as the platform model catalog.
	scope namespaceScope
	// activity is the namespace activity action the route records, if any.
	activity string
}

// readAccess, writeAccess and deleteAccess accept users and keys at that level.
func readAccess(scope namespaceScope) routeAccess {
	return routeAccess{kind: accessKeyed, level: levelRead, scope: scope}
}

func writeAccess(scope namespaceScope) routeAccess {
	return routeAccess{kind: accessKeyed, level: levelWrite, scope: scope}
}

func deleteAccess(scope namespaceScope) routeAccess {
	return routeAccess{kind: accessKeyed, level: levelDelete, scope: scope}
}

// globalRead accepts any user and any key, for data that belongs to no namespace.
func globalRead() routeAccess {
	return routeAccess{kind: accessKeyed, level: levelRead}
}

// userOnly accepts signed-in users and refuses every API key.
func userOnly() routeAccess { return routeAccess{kind: accessUserOnly} }

// publicAccess binds no authentication: the handler authenticates the caller itself.
func publicAccess() routeAccess { return routeAccess{kind: accessPublic} }

// logs names the namespace activity action a route records.
func (a routeAccess) logs(action string) routeAccess {
	a.activity = action
	return a
}

// namespacePath scopes a route to the namespace ID in a path parameter.
func namespacePath(param string) namespaceScope {
	return func(e *core.RequestEvent) string { return e.Request.PathValue(param) }
}

// recordPath scopes a route to the namespace of a record named in a path parameter.
func recordPath(collection, param string) namespaceScope {
	return func(e *core.RequestEvent) string {
		r, err := e.App.FindRecordById(collection, e.Request.PathValue(param))
		if err != nil {
			return ""
		}
		return r.GetString("namespace")
	}
}

func servicePath(param string) namespaceScope { return recordPath("services", param) }
func volumePath(param string) namespaceScope  { return recordPath("volumes", param) }

var routeRegistry = struct {
	sync.RWMutex
	routes map[string]routeAccess
}{routes: map[string]routeAccess{}}

// routePolicy is the declaration for a route pattern, such as "GET /api/namespaces/{id}/usage".
func routePolicy(pattern string) (routeAccess, bool) {
	routeRegistry.RLock()
	defer routeRegistry.RUnlock()
	a, ok := routeRegistry.routes[pattern]
	return a, ok
}

// routePatterns lists every declared route pattern, for tests and documentation.
func routePatterns() []string {
	routeRegistry.RLock()
	defer routeRegistry.RUnlock()
	out := make([]string, 0, len(routeRegistry.routes))
	for pattern := range routeRegistry.routes {
		out = append(out, pattern)
	}
	sort.Strings(out)
	return out
}

// routeActivity is the activity action declared for a route pattern.
func routeActivity(pattern string) string {
	a, _ := routePolicy(pattern)
	return a.activity
}

// apiRoutes registers custom routes together with their access declaration.
type apiRoutes struct {
	router *router.Router[*core.RequestEvent]
}

func newRoutes(se *core.ServeEvent) apiRoutes { return apiRoutes{router: se.Router} }

func (r apiRoutes) handle(method, path string, action func(*core.RequestEvent) error, a routeAccess) *router.Route[*core.RequestEvent] {
	if a.kind == 0 {
		panic("route " + method + " " + path + " has no access declaration")
	}
	if a.kind == accessKeyed && levelRank(a.level) == 0 {
		panic("route " + method + " " + path + " has no access level")
	}
	pattern := method + " " + path
	routeRegistry.Lock()
	routeRegistry.routes[pattern] = a
	routeRegistry.Unlock()
	route := r.router.Route(method, path, action)
	switch a.kind {
	case accessKeyed:
		route.Bind(apis.RequireAuth("users", apiKeysCollection))
	case accessUserOnly:
		route.Bind(apis.RequireAuth("users"))
	}
	return route
}

func (r apiRoutes) GET(path string, action func(*core.RequestEvent) error, a routeAccess) *router.Route[*core.RequestEvent] {
	return r.handle(http.MethodGet, path, action, a)
}

func (r apiRoutes) POST(path string, action func(*core.RequestEvent) error, a routeAccess) *router.Route[*core.RequestEvent] {
	return r.handle(http.MethodPost, path, action, a)
}

func (r apiRoutes) PUT(path string, action func(*core.RequestEvent) error, a routeAccess) *router.Route[*core.RequestEvent] {
	return r.handle(http.MethodPut, path, action, a)
}

func (r apiRoutes) PATCH(path string, action func(*core.RequestEvent) error, a routeAccess) *router.Route[*core.RequestEvent] {
	return r.handle(http.MethodPatch, path, action, a)
}

func (r apiRoutes) DELETE(path string, action func(*core.RequestEvent) error, a routeAccess) *router.Route[*core.RequestEvent] {
	return r.handle(http.MethodDelete, path, action, a)
}

// authorizeKeyRoute checks an API key request against its route's declaration. Record API
// routes are checked against the collection's declaration instead.
func authorizeKeyRoute(e *core.RequestEvent, key *core.Record) error {
	if isRecordRoute(e.Request.Pattern) {
		return authorizeKeyRecords(e, key)
	}
	a, ok := routePolicy(e.Request.Pattern)
	if !ok || a.kind != accessKeyed {
		return e.ForbiddenError("This endpoint does not accept API keys.", nil)
	}
	if !levelCovers(key.GetString("level"), a.level) {
		return e.ForbiddenError(levelMessage(a.level), nil)
	}
	// The handler checks the role it needs. Here a key must at least read the namespace.
	if a.scope != nil && !canAccessID(e.App, key, a.scope(e), "readers") {
		return e.NotFoundError("Resource not found.", nil)
	}
	return nil
}

func levelMessage(level string) string {
	switch level {
	case levelDelete:
		return "This API key needs Read + Write + Delete access."
	default:
		return "This API key needs Read + Write access."
	}
}
