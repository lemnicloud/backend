package migrations

import (
	"sort"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Each namespace gets a VictoriaLogs AccountID. 0 stays empty: it holds logs written
// before tenants, and the console never reads it. ProjectID is always 0.
func init() {
	m.Register(logAccountUp, logAccountDown)
}

func logAccountUp(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.Add(&core.NumberField{Name: "logs_account_id", OnlyInt: true, Min: types.Pointer(0.0), Hidden: true})
	if err := app.Save(namespaces); err != nil {
		return err
	}
	if _, err := app.DB().NewQuery(`CREATE TABLE log_account (id INTEGER PRIMARY KEY CHECK (id = 1), next INTEGER NOT NULL)`).Execute(); err != nil {
		return err
	}
	records, err := app.FindAllRecords("namespaces")
	if err != nil {
		return err
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Id < records[j].Id })
	for i, r := range records {
		_, err := app.DB().NewQuery(`UPDATE namespaces SET logs_account_id = {:n} WHERE id = {:id}`).
			Bind(dbx.Params{"n": i + 1, "id": r.Id}).Execute()
		if err != nil {
			return err
		}
	}
	if _, err := app.DB().NewQuery(`INSERT INTO log_account (id, next) VALUES (1, {:n})`).
		Bind(dbx.Params{"n": len(records) + 1}).Execute(); err != nil {
		return err
	}
	namespaces, err = app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.AddIndex("idx_namespaces_logs_account", true, "logs_account_id", "")
	return app.Save(namespaces)
}

func logAccountDown(app core.App) error {
	if _, err := app.DB().NewQuery(`DROP TABLE IF EXISTS log_account`).Execute(); err != nil {
		return err
	}
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.RemoveByName("logs_account_id")
	return app.Save(namespaces)
}
