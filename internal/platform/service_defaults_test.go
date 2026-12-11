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
	runtime.Set("default_port", 8069)
	runtime.Set("default_additional_ports", []map[string]any{
		{"port": 8072, "label": "websocket", "routes": []map[string]any{{"path": "/websocket"}}},
	})
	if err := app.Save(runtime); err != nil {
		t.Fatal(err)
	}
	developer, _ := newUser(t, app, "devon")
	mustCreate(t, app, "namespace_members", map[string]any{"namespace": svc.GetString("namespace"), "user": developer.Id, "role": "developer"})
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	body := func(name string, extra string) string {
		return `{"name":"` + name + `","namespace":"` + svc.GetString("namespace") + `","runtime":"` + runtime.Id +
			`","tier":"` + svc.GetString("tier") + `","type":"web","repo_url":"https://git.example.com/odoo.git","entrypoint":"angelbase-odoo","port":8069` + extra + `}`
	}
	send := func(auth, method, path, payload string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(payload))
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, raw
	}
	createAs := func(auth, name, extra string) *core.Record {
		t.Helper()
		status, raw := send(auth, "POST", "/api/collections/services/records", body(name, extra))
		if status != 200 {
			t.Fatalf("create %s: %d %s", name, status, raw)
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
	create := func(name, extra string) *core.Record { t.Helper(); return createAs(token, name, extra) }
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

	// The console sends its prefilled list, which equals the defaults, then posts
	// the routes it kept. The backend must not create them a second time.
	prefilled := create("console-prefill", `,"additional_ports":[{"slot":1,"port":8072,"label":"websocket"}]`)
	if len(routes(prefilled.Id)) != 0 {
		t.Fatalf("explicit default ports got backend routes: %+v", routes(prefilled.Id))
	}
	if status, raw := send(token, "POST", "/api/services/"+prefilled.Id+"/routes", `{"path":"/websocket","target":"`+prefilled.Id+`","target_port":1}`); status != 200 {
		t.Fatalf("console route after prefilled create: %d %s", status, raw)
	}

	// A developer may take the runtime's defaults, but not choose ports. The
	// console sends a developer's create without port or additional_ports.
	devToken := userToken(t, app, "devon")
	devBody := strings.Replace(body("developer-defaults", ""), `,"port":8069`, "", 1)
	status, raw := send(devToken, "POST", "/api/collections/services/records", devBody)
	if status != 200 {
		t.Fatalf("developer create with defaults: %d %s", status, raw)
	}
	devSeeded, err := app.FindFirstRecordByData("services", "name", "developer-defaults")
	if err != nil {
		t.Fatal(err)
	}
	if got := additionalPorts(devSeeded); devSeeded.GetInt("port") != 8069 || len(got) != 1 || got[0].Port != 8072 || len(routes(devSeeded.Id)) != 1 {
		t.Fatalf("developer defaults: port %d, ports %+v, routes %+v", devSeeded.GetInt("port"), got, routes(devSeeded.Id))
	}
	if status, raw := send(devToken, "POST", "/api/collections/services/records", body("developer-ports", `,"additional_ports":[{"slot":2,"port":9000}]`)); status != 403 {
		t.Fatalf("developer explicit ports: %d %s", status, raw)
	}
}
