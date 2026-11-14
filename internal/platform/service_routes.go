package platform

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Routes apply on all of a service's addresses, ahead of the service itself. A path is kept as it
// is, so the target sees /api/users, unless the route strips it, and the target sees /users.
// A route covers its path and everything under it, and sends its path without a slash to the
// one with it; an exact route answers its path alone, as it is, and nothing under it.
const maxServiceRoutes = 20

var routePathRe = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+$`)

// Paths the platform answers on every hostname: domain checks and certificate validation. The
// rest of /.well-known is the services', for files like Apple Pay's domain association.
var reservedRoutePaths = []string{"/.well-known/angelcloud", "/.well-known/acme-challenge"}

// normalizeRoutePath accepts api, /api and /api/, and returns /api. exact says the route is for
// that path alone.
func normalizeRoutePath(raw string, exact bool) (string, error) {
	path := "/" + strings.Trim(strings.TrimSpace(raw), "/")
	if path == "/" {
		return "", errors.New("Enter a path, like /api.")
	}
	if len(path) > 128 {
		return "", errors.New("A path can be up to 128 characters.")
	}
	if !routePathRe.MatchString(path) {
		return "", errors.New("A path can use letters, digits, dots, dashes, underscores and slashes.")
	}
	for _, segment := range strings.Split(path[1:], "/") {
		if segment == "." || segment == ".." {
			return "", errors.New("A path can't include . or .. as a segment.")
		}
	}
	// Paths match without regard to case, and a route covers everything under it, so neither
	// a reserved path nor one that contains it, like /.well-known, can be a route. An exact
	// route contains nothing, so it can be /.well-known.
	lower := strings.ToLower(path)
	for _, reserved := range reservedRoutePaths {
		if lower == reserved || strings.HasPrefix(lower, reserved+"/") || !exact && strings.HasPrefix(reserved, lower+"/") {
			return "", errors.New(reserved + " is reserved for the platform.")
		}
	}
	return path, nil
}

func (p *Platform) createServiceRoute(e *core.RequestEvent) error {
	svc, err := domainService(e, "admins")
	if err != nil {
		return err
	}
	if svc.GetString("type") != "web" {
		return e.BadRequestError("Routes require a web service.", nil)
	}
	var body struct {
		Path       string `json:"path"`
		Target     string `json:"target"`
		Strip      bool   `json:"strip_path"`
		Exact      bool   `json:"exact"`
		TargetPort int    `json:"target_port"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Enter a path and choose a service.", err)
	}
	path, err := normalizeRoutePath(body.Path, body.Exact)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	target, err := e.App.FindRecordById("services", body.Target)
	if err != nil || target.GetString("namespace") != svc.GetString("namespace") {
		return e.BadRequestError("Choose a service in this namespace.", nil)
	}
	if target.GetString("type") != "web" {
		return e.BadRequestError("Choose a web service: only those can receive requests.", nil)
	}
	if body.TargetPort < 0 || body.TargetPort > 9 || (target.Id != svc.Id && body.TargetPort != 0) {
		return e.BadRequestError("Other services can only receive traffic on their primary port.", nil)
	}
	if configuredPort(target, body.TargetPort) == 0 {
		return e.BadRequestError("Choose a configured destination port.", nil)
	}
	var created *core.Record
	err = e.App.RunInTransaction(func(tx core.App) error {
		existing, err := tx.FindAllRecords("service_routes", dbx.HashExp{"service": svc.Id})
		if err != nil {
			return err
		}
		if len(existing) >= maxServiceRoutes {
			return e.BadRequestError(fmt.Sprintf("A service can have up to %d routes.", maxServiceRoutes), nil)
		}
		for _, r := range existing {
			// Paths match without regard to case at the edge, so /API and /api are one route.
			// A path can have an exact route and one for everything under it.
			if strings.EqualFold(r.GetString("path"), path) && r.GetBool("exact") == body.Exact {
				if body.Exact {
					return e.BadRequestError(r.GetString("path")+" already has an exact route.", nil)
				}
				return e.BadRequestError(r.GetString("path")+" already has a route.", nil)
			}
		}
		created, err = newRecord(tx, "service_routes", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "path": path, "target": target.Id, "target_port": body.TargetPort, "strip_path": body.Strip, "exact": body.Exact})
		return err
	})
	if err != nil {
		return err
	}
	return e.JSON(200, created)
}

func (p *Platform) deleteServiceRoute(e *core.RequestEvent) error {
	svc, err := domainService(e, "admins")
	if err != nil {
		return err
	}
	route, err := e.App.FindRecordById("service_routes", e.Request.PathValue("route"))
	if err != nil || route.GetString("service") != svc.Id {
		return e.NotFoundError("Route not found.", nil)
	}
	if err := e.App.Delete(route); err != nil {
		return err
	}
	return e.NoContent(204)
}
