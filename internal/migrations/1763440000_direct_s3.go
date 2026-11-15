package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("runners")
		if err != nil {
			return err
		}
		c.Fields.Add(&core.TextField{Name: "grpc_endpoint", Max: 512}, &core.TextField{Name: "storage_instance", Max: 128}, &core.TextField{Name: "storage_revision", Max: 64}, &core.TextField{Name: "storage_session", Hidden: true, Max: 128}, &core.DateField{Name: "storage_last_contact"})
		if err = app.Save(c); err != nil {
			return err
		}
		_, err = app.DB().NewQuery("CREATE TABLE IF NOT EXISTS s3_activity_resources(kind TEXT NOT NULL,lookup_key TEXT NOT NULL,namespace TEXT NOT NULL,record_id TEXT NOT NULL,name TEXT NOT NULL,PRIMARY KEY(kind,lookup_key))").Execute()
		return err
	}, nil)
}
