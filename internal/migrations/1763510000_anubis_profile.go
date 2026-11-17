package migrations

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"slices"
)

func init() { m.Register(migrateAnubisProfile, rollbackAnubisProfile) }

func migrateAnubisProfile(app core.App) error {
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	kind := configs.Fields.GetByName("kind").(*core.SelectField)
	if !slices.Contains(kind.Values, "anubis") {
		kind.Values = append(kind.Values, "anubis")
	}
	if err = app.Save(configs); err != nil {
		return err
	}
	profile, err := app.FindFirstRecordByData("edge_configs", "kind", "anubis")
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		name := "Anubis bot protection"
		for suffix := 1; ; suffix++ {
			_, lookupErr := app.FindFirstRecordByData("edge_configs", "name", name)
			if errors.Is(lookupErr, sql.ErrNoRows) {
				break
			}
			if lookupErr != nil {
				return lookupErr
			}
			name = fmt.Sprintf("Anubis bot protection (native %d)", suffix)
		}
		profile = core.NewRecord(configs)
		profile.Set("name", name)
		profile.Set("kind", "anubis")
		profile.Set("description", "Challenge bots before they reach your service.")
		profile.Set("icon", "shield")
		profile.Set("config", map[string]any{"mode": "forward_auth"})
		profile.Set("default_enabled", false)
		if err = app.Save(profile); err != nil {
			return err
		}
	}
	services, err := app.FindAllRecords("services")
	if err != nil {
		return err
	}
	for _, svc := range services {
		if !svc.GetBool("anubis_enabled") {
			continue
		}
		ids := svc.GetStringSlice("edge_configs")
		if !slices.Contains(ids, profile.Id) {
			svc.Set("edge_configs", append(ids, profile.Id))
		}
		raw, err := json.Marshal(svc.GetStringSlice("edge_configs"))
		if err != nil {
			return err
		}
		if _, err = app.DB().Update("services", dbx.Params{"edge_configs": string(raw)}, dbx.HashExp{"id": svc.Id}).Execute(); err != nil {
			return err
		}
	}
	collection, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	collection.Fields.RemoveByName("anubis_enabled")
	return app.Save(collection)
}

func rollbackAnubisProfile(app core.App) error {
	collection, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	collection.Fields.Add(&core.BoolField{Name: "anubis_enabled"})
	if err = app.Save(collection); err != nil {
		return err
	}
	profiles, err := app.FindAllRecords("edge_configs")
	if err != nil {
		return err
	}
	ids := []string{}
	for _, profile := range profiles {
		if profile.GetString("kind") == "anubis" {
			ids = append(ids, profile.Id)
		}
	}
	services, err := app.FindAllRecords("services")
	if err != nil {
		return err
	}
	for _, svc := range services {
		selected := svc.GetStringSlice("edge_configs")
		keep := slices.DeleteFunc(slices.Clone(selected), func(id string) bool { return slices.Contains(ids, id) })
		if len(keep) == len(selected) {
			continue
		}
		raw, err := json.Marshal(keep)
		if err != nil {
			return err
		}
		if _, err = app.DB().Update("services", dbx.Params{"edge_configs": string(raw), "anubis_enabled": true}, dbx.HashExp{"id": svc.Id}).Execute(); err != nil {
			return err
		}
	}
	for _, profile := range profiles {
		if slices.Contains(ids, profile.Id) {
			if err = app.Delete(profile); err != nil {
				return err
			}
		}
	}
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	kind := configs.Fields.GetByName("kind").(*core.SelectField)
	kind.Values = slices.DeleteFunc(kind.Values, func(v string) bool { return v == "anubis" })
	return app.Save(configs)
}
