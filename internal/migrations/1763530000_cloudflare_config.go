package migrations

import (
	"encoding/json"
	"os"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(importCloudflareConfig, func(core.App) error { return nil }) // Keep operator credentials on rollback.
}

// Import once on the host; the token never passes through deployment output.
func importCloudflareConfig(app core.App) error {
	token := os.Getenv("CLOUDFLARE_API_TOKEN")
	if token == "" {
		return nil
	}
	count, err := app.CountRecords("platform_config", dbx.HashExp{"key": "edge.cloudflare_api_token", "scope": "global"})
	if err != nil || count > 0 {
		return err
	}
	collection, err := app.FindCollectionByNameOrId("platform_config")
	if err != nil {
		return err
	}
	record := core.NewRecord(collection)
	record.Set("key", "edge.cloudflare_api_token")
	record.Set("scope", "global")
	value, _ := json.Marshal(token)
	record.Set("value", json.RawMessage(value))
	record.Set("version", 1)
	return app.Save(record)
}
