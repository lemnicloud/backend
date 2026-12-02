package migrations

import (
	"slices"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Dynamic client registration: clients get a "dcr" source and a creation date, which cleanup
// reads, and oauth.dcr_clients starts with Gemini. Gemini registers six callbacks, on Google's
// three redirect hosts and two paths, each ending in its connection's ID. The prefixes stop at
// user_bound_custom-mcp-: the hosts alone also relay codes to any Google Cloud project, and
// project IDs can't contain "_".
const dcrClientsKey = "oauth.dcr_clients"

var dcrClientsDefault = []map[string]any{{
	"name": "Gemini",
	"callback_prefixes": []string{
		"https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-",
		"https://oauth-redirect.googleusercontent.com/a/user_bound_custom-mcp-",
		"https://oauth-redirect-sandbox.googleusercontent.com/r/user_bound_custom-mcp-",
		"https://oauth-redirect-sandbox.googleusercontent.com/a/user_bound_custom-mcp-",
		"https://oauth-redirect-test.googleusercontent.com/r/user_bound_custom-mcp-",
		"https://oauth-redirect-test.googleusercontent.com/a/user_bound_custom-mcp-",
	},
}}

func init() {
	m.Register(func(app core.App) error {
		clients, err := app.FindCollectionByNameOrId("oauth_clients")
		if err != nil {
			return err
		}
		source, ok := clients.Fields.GetByName("source").(*core.SelectField)
		if ok && !slices.Contains(source.Values, "dcr") {
			source.Values = append(source.Values, "dcr")
		}
		if clients.Fields.GetByName("created") == nil {
			clients.Fields.Add(&core.AutodateField{Name: "created", OnCreate: true})
		}
		if err := app.Save(clients); err != nil {
			return err
		}
		set, err := app.CountRecords("platform_config", dbx.HashExp{"key": dcrClientsKey, "scope": "global"})
		if err != nil || set > 0 {
			return err
		}
		config, err := app.FindCollectionByNameOrId("platform_config")
		if err != nil {
			return err
		}
		r := core.NewRecord(config)
		r.Set("key", dcrClientsKey)
		r.Set("scope", "global")
		r.Set("value", dcrClientsDefault)
		return app.Save(r)
	}, func(app core.App) error {
		rows, err := app.FindAllRecords("platform_config", dbx.HashExp{"key": dcrClientsKey, "scope": "global"})
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := app.Delete(r); err != nil {
				return err
			}
		}
		registered, err := app.FindAllRecords("oauth_clients", dbx.HashExp{"source": "dcr"})
		if err != nil {
			return err
		}
		for _, r := range registered {
			if err := app.Delete(r); err != nil {
				return err
			}
		}
		clients, err := app.FindCollectionByNameOrId("oauth_clients")
		if err != nil {
			return err
		}
		if source, ok := clients.Fields.GetByName("source").(*core.SelectField); ok {
			source.Values = slices.DeleteFunc(source.Values, func(v string) bool { return v == "dcr" })
		}
		clients.Fields.RemoveByName("created")
		return app.Save(clients)
	})
}
