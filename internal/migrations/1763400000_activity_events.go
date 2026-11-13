package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		ns, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		c := core.NewBaseCollection("activity_events")
		c.Fields.Add(&core.RelationField{Name: "namespace", CollectionId: ns.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.NumberField{Name: "sequence", OnlyInt: true}, &core.JSONField{Name: "details", MaxSize: 8192})
		for _, name := range []string{"request_id", "operation_key", "action", "source", "actor_kind", "actor_id", "actor_label", "resource_type", "resource_id", "resource_name", "result", "http_method", "route", "error_code"} {
			c.Fields.Add(&core.TextField{Name: name, Max: 512})
		}
		c.Fields.Add(&core.NumberField{Name: "http_status", OnlyInt: true})
		addTimestamps(c)
		c.AddIndex("idx_activity_sequence", true, "sequence", "")
		c.AddIndex("idx_activity_namespace", false, "namespace, sequence", "")
		c.AddIndex("idx_activity_action", false, "namespace, action, sequence", "")
		c.AddIndex("idx_activity_operation", true, "namespace, source, operation_key", "")
		if err := app.Save(c); err != nil {
			return err
		}
		_, err = app.DB().NewQuery("CREATE TABLE _angelcloud_activity_sequence (id INTEGER PRIMARY KEY CHECK(id=1), value INTEGER NOT NULL); INSERT INTO _angelcloud_activity_sequence VALUES (1,0)").Execute()
		return err
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("activity_events")
		if err != nil {
			return err
		}
		if err := app.Delete(c); err != nil {
			return err
		}
		_, err = app.DB().NewQuery("DROP TABLE IF EXISTS _angelcloud_activity_sequence").Execute()
		return err
	})
}
