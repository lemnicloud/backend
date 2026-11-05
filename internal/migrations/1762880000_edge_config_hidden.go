package migrations

import (
	"encoding/json"
	"fmt"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Hidden edge configs hold the default proxy JSON and are not shown as tiles.
// An existing edge.service_proxy value moves onto one of those configs, then the key is removed.
func init() {
	m.Register(edgeConfigHiddenUp, edgeConfigHiddenDown)
}

func edgeConfigHiddenUp(app core.App) error {
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	configs.Fields.Add(&core.BoolField{Name: "hidden"})
	if err := app.Save(configs); err != nil {
		return err
	}

	rec, err := app.FindFirstRecordByFilter("platform_config", "key = 'edge.service_proxy' && scope = 'global'")
	if err != nil {
		return nil
	}
	raw := rec.GetString("value")
	if raw != "" && raw != "null" {
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
			if err == nil {
				err = fmt.Errorf("edge.service_proxy must be a JSON object")
			}
			return err
		}
		if _, findErr := app.FindFirstRecordByData("edge_configs", "name", "service-proxy"); findErr != nil {
			row := core.NewRecord(configs)
			row.Set("name", "service-proxy")
			row.Set("hidden", true)
			row.Set("config", obj)
			if err := app.Save(row); err != nil {
				return err
			}
		}
	}
	return app.Delete(rec)
}

func edgeConfigHiddenDown(app core.App) error {
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	configs.Fields.RemoveByName("hidden")
	return app.Save(configs)
}
