package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() { m.Register(serviceOperationsUp, serviceOperationsDown) }
func serviceOperationsUp(app core.App) error {
	for _, name := range []string{"runtimes", "runtime_versions"} {
		c, e := app.FindCollectionByNameOrId(name)
		if e != nil {
			return e
		}
		c.Fields.Add(&core.TextField{Name: "rpc", Max: 200})
		if e = app.Save(c); e != nil {
			return e
		}
	}
	ns, e := app.FindCollectionByNameOrId("namespaces")
	if e != nil {
		return e
	}
	svc, e := app.FindCollectionByNameOrId("services")
	if e != nil {
		return e
	}
	c := core.NewBaseCollection("service_operation_runs")
	c.Fields.Add(&core.RelationField{Name: "namespace", CollectionId: ns.Id, Required: true, MaxSelect: 1, CascadeDelete: true}, &core.RelationField{Name: "service", CollectionId: svc.Id, Required: true, MaxSelect: 1, CascadeDelete: true})
	for _, n := range []string{"operation", "request_key", "actor", "runtime_version", "cell", "descriptor_hash", "status", "error_code"} {
		c.Fields.Add(&core.TextField{Name: n, Max: 200})
	}
	c.Fields.Add(&core.JSONField{Name: "events", MaxSize: 1 << 20})
	addTimestamps(c)
	c.AddIndex("idx_operation_request", true, "service, actor, request_key", "")
	c.AddIndex("idx_operation_active", true, "service", "status IN ('queued','running')")
	return app.Save(c)
}
func serviceOperationsDown(app core.App) error {
	c, e := app.FindCollectionByNameOrId("service_operation_runs")
	if e != nil {
		return e
	}
	if e = app.Delete(c); e != nil {
		return e
	}
	for _, name := range []string{"runtime_versions", "runtimes"} {
		c, e = app.FindCollectionByNameOrId(name)
		if e != nil {
			return e
		}
		c.Fields.RemoveByName("rpc")
		if e = app.Save(c); e != nil {
			return e
		}
	}
	return nil
}
