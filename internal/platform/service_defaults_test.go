package platform

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func TestServiceCreateAppliesRuntimeDefaults(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	runtime, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	runtime.Set("default_additional_ports", []map[string]any{
		{"port": 8072, "label": "websocket", "routes": []map[string]any{{"path": "/websocket"}}},
	})
	if err := app.Save(runtime); err != nil {
		t.Fatal(err)
	}
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	body := func(name string, extra string) string {
		return `{"name":"` + name + `","namespace":"` + svc.GetString("namespace") + `","runtime":"` + runtime.Id +
			`","tier":"` + svc.GetString("tier") + `","type":"web","repo_url":"https://git.example.com/odoo.git","entrypoint":"angelbase-odoo","port":8069` + extra + `}`
	}
	create := func(name, extra string) *core.Record {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+"/api/collections/services/records", strings.NewReader(body(name, extra)))
		req.Header.Set("Authorization", token)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatalf("create %s: %d %s", name, res.StatusCode, raw)
		}
		var row struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		record, err := app.FindRecordById("services", row.ID)
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	routes := func(serviceID string) []*core.Record {
		t.Helper()
		list, err := app.FindAllRecords("service_routes", dbx.HashExp{"service": serviceID})
		if err != nil {
			t.Fatal(err)
		}
		return list
	}

	seeded := create("with-defaults", "")
	if got := additionalPorts(seeded); len(got) != 1 || got[0].Slot != 1 || got[0].Port != 8072 {
		t.Fatalf("seeded ports = %+v", got)
	}
	list := routes(seeded.Id)
	if len(list) != 1 || list[0].GetString("path") != "/websocket" || list[0].GetString("target") != seeded.Id || list[0].GetInt("target_port") != 1 {
		t.Fatalf("seeded routes = %+v", list)
	}

	explicitEmpty := create("without-defaults", `,"additional_ports":[]`)
	if got := additionalPorts(explicitEmpty); len(got) != 0 || len(routes(explicitEmpty.Id)) != 0 {
		t.Fatalf("explicit empty ports got defaults: %+v, %+v", additionalPorts(explicitEmpty), routes(explicitEmpty.Id))
	}

	explicit := create("with-own-ports", `,"additional_ports":[{"slot":2,"port":9000}]`)
	if got := additionalPorts(explicit); len(got) != 1 || got[0].Slot != 2 || got[0].Port != 9000 {
		t.Fatalf("explicit ports = %+v", got)
	}
	if len(routes(explicit.Id)) != 0 {
		t.Fatalf("explicit ports got default routes: %+v", routes(explicit.Id))
	}
}
