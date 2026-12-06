package migrations

import (
	"slices"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// OAuth clients no longer need an allowlist: anyone may register (DCR) or publish a client
// metadata document (CIMD). oauth.verified_callbacks replaces oauth.dcr_clients and
// oauth.cimd_hosts. It names the callbacks the operator has checked, and the consent page warns
// about any other. A callback ending in "*" is a prefix an ID follows; any other matches whole.
//
// The new key keeps each oauth.dcr_clients entry, its prefixes ending in "*", and adds the
// callbacks of the agents that connected through CIMD (ChatGPT, Claude, Cursor) and Grok's,
// which Cursor's metadata document also lists. Gemini's prefixes stop at
// user_bound_custom-mcp-: the hosts also relay codes to any Google Cloud project, and project
// IDs can't contain "_".
const verifiedCallbacksKey = "oauth.verified_callbacks"

var verifiedCallbacksDefault = []map[string]any{
	{"name": "ChatGPT", "callbacks": []string{"https://chatgpt.com/connector_platform_oauth_redirect"}},
	{"name": "Claude", "callbacks": []string{"https://claude.ai/api/mcp/auth_callback"}},
	{"name": "Cursor", "callbacks": []string{"https://www.cursor.com/agents/mcp/oauth/callback", "https://www.cursor.com/bot/mcp/oauth/callback"}},
	{"name": "Gemini", "callbacks": []string{
		"https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-*",
		"https://oauth-redirect.googleusercontent.com/a/user_bound_custom-mcp-*",
		"https://oauth-redirect-sandbox.googleusercontent.com/r/user_bound_custom-mcp-*",
		"https://oauth-redirect-sandbox.googleusercontent.com/a/user_bound_custom-mcp-*",
		"https://oauth-redirect-test.googleusercontent.com/r/user_bound_custom-mcp-*",
		"https://oauth-redirect-test.googleusercontent.com/a/user_bound_custom-mcp-*",
	}},
	{"name": "Grok", "callbacks": []string{"https://grok.com/connectors-oauth-exchange-code/"}},
}

func init() {
	m.Register(func(app core.App) error {
		set, err := app.CountRecords("platform_config", dbx.HashExp{"key": verifiedCallbacksKey, "scope": "global"})
		if err != nil {
			return err
		}
		if set == 0 {
			entries := []map[string]any{}
			names := []string{}
			// The operator's oauth.dcr_clients entries come first, as they were.
			if old, err := app.FindFirstRecordByFilter("platform_config", "scope = 'global' && key = {:key}", dbx.Params{"key": dcrClientsKey}); err == nil {
				var dcr []struct {
					Name     string   `json:"name"`
					Prefixes []string `json:"callback_prefixes"`
					Exact    []string `json:"callbacks"`
				}
				if old.UnmarshalJSONField("value", &dcr) == nil {
					for _, entry := range dcr {
						callbacks := slices.Clone(entry.Exact)
						for _, prefix := range entry.Prefixes {
							callbacks = append(callbacks, prefix+"*")
						}
						name := strings.TrimSpace(entry.Name)
						if name == "" || len(callbacks) == 0 || slices.Contains(names, name) {
							continue
						}
						entries = append(entries, map[string]any{"name": name, "callbacks": callbacks})
						names = append(names, name)
					}
				}
			}
			for _, entry := range verifiedCallbacksDefault {
				if !slices.Contains(names, entry["name"].(string)) {
					entries = append(entries, entry)
				}
			}
			config, err := app.FindCollectionByNameOrId("platform_config")
			if err != nil {
				return err
			}
			r := core.NewRecord(config)
			r.Set("key", verifiedCallbacksKey)
			r.Set("scope", "global")
			r.Set("value", entries)
			if err := app.Save(r); err != nil {
				return err
			}
		}
		for _, key := range []string{dcrClientsKey, "oauth.cimd_hosts"} {
			rows, err := app.FindAllRecords("platform_config", dbx.HashExp{"key": key, "scope": "global"})
			if err != nil {
				return err
			}
			for _, row := range rows {
				if err := app.Delete(row); err != nil {
					return err
				}
			}
		}
		return nil
	}, func(app core.App) error {
		rows, err := app.FindAllRecords("platform_config", dbx.HashExp{"key": verifiedCallbacksKey, "scope": "global"})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := app.Delete(row); err != nil {
				return err
			}
		}
		return nil
	})
}
