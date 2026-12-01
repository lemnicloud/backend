package migrations

import (
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// API keys may expand a record's relations to show names instead of IDs. PocketBase checks
// each related collection's view rule during expansion, so these collections let keys view
// records. Keys still can't list or read them through the records API: the platform's key
// middleware keeps them closed (keyClosedCollections). Runtimes, tiers, and edge configs
// are the platform's catalog; a key sees only its own namespace's secrets, without their
// hidden credential fields.
var apiKeyExpandRules = []struct{ collection, clause string }{
	{"runtimes", `@request.auth.collectionName = "api_keys"`},
	{"tiers", `@request.auth.collectionName = "api_keys"`},
	{"edge_configs", `@request.auth.collectionName = "api_keys"`},
	{"secrets", `@request.auth.collectionName = "api_keys" && @request.auth.namespace = namespace`},
}

func withExpandClause(rule *string, clause string) *string {
	if rule == nil {
		return types.Pointer(clause)
	}
	return types.Pointer("(" + *rule + ") || (" + clause + ")")
}

func withoutExpandClause(rule *string, clause string) *string {
	if rule == nil || *rule == clause {
		return nil
	}
	if inner, ok := strings.CutSuffix(*rule, ") || ("+clause+")"); ok {
		return types.Pointer(strings.TrimPrefix(inner, "("))
	}
	return rule
}

func setAPIKeyExpandRules(app core.App, add bool) error {
	for _, target := range apiKeyExpandRules {
		c, err := app.FindCollectionByNameOrId(target.collection)
		if err != nil {
			return err
		}
		if add {
			c.ViewRule = withExpandClause(c.ViewRule, target.clause)
		} else {
			c.ViewRule = withoutExpandClause(c.ViewRule, target.clause)
		}
		if err := app.Save(c); err != nil {
			return err
		}
	}
	return nil
}

func init() {
	m.Register(func(app core.App) error {
		return setAPIKeyExpandRules(app, true)
	}, func(app core.App) error {
		return setAPIKeyExpandRules(app, false)
	})
}
