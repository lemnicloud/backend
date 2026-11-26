package migrations

import (
	"bytes"
	"encoding/json"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// The landing page's demo: one Bun file, its build script and its start command, shown in
// the hero editor; the browser carries it into the new-service form (docs/landing-demo.md). Each key is
// added here unless an operator has already set it. Rolling back removes only the values
// this migration wrote and nobody changed since.
func init() {
	m.Register(landingDemoUp, landingDemoDown)
}

const landingDemoSource = `import { Elysia, t } from "elysia";

const port = Number(process.env.PORT) || 3000;

new Elysia()
  .get("/", () => "Hello from Elysia on angelcloud")
  .get("/hello/:name", ({ params }) => ` + "`Hello, ${params.name}`" + `)
  .post(
    "/echo",
    { body: t.Object({ message: t.String() }) },
    ({ body }) => body,
  )
  .listen(port);

console.log(` + "`Listening on port ${port}`" + `);
`

// Ordered so the up migration writes the keys in a stable order.
var landingDemoDefaults = []struct{ key, value string }{
	{"services.demo.source_filename", "server.ts"},
	{"services.demo.source_code", landingDemoSource},
	{"services.demo.build_script", "bun add elysia@rc"},
	{"services.demo.entrypoint", "bun server.ts"},
}

func landingDemoUp(app core.App) error {
	config, err := app.FindCollectionByNameOrId("platform_config")
	if err != nil {
		return err
	}
	for _, d := range landingDemoDefaults {
		set, err := app.CountRecords("platform_config", dbx.HashExp{"key": d.key, "scope": "global"})
		if err != nil {
			return err
		}
		if set > 0 {
			continue
		}
		value, err := json.Marshal(d.value)
		if err != nil {
			return err
		}
		r := core.NewRecord(config)
		r.Set("key", d.key)
		r.Set("scope", "global")
		r.Set("value", json.RawMessage(value))
		r.Set("version", 1)
		if err := app.Save(r); err != nil {
			return err
		}
	}
	return nil
}

func landingDemoDown(app core.App) error {
	for _, d := range landingDemoDefaults {
		want, err := json.Marshal(d.value)
		if err != nil {
			return err
		}
		rows, err := app.FindAllRecords("platform_config", dbx.HashExp{"key": d.key, "scope": "global"})
		if err != nil {
			return err
		}
		for _, r := range rows {
			if !landingDemoSameJSON(r.GetString("value"), want) {
				continue
			}
			if err := app.Delete(r); err != nil {
				return err
			}
		}
	}
	return nil
}

// landingDemoSameJSON compares two JSON values after normalizing their encoding.
func landingDemoSameJSON(stored string, want []byte) bool {
	var a, b any
	if json.Unmarshal([]byte(stored), &a) != nil || json.Unmarshal(want, &b) != nil {
		return false
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}
