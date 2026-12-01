package platform

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func TestConsoleRecordAccess(t *testing.T) {
	app := newApp(t)
	svc, _, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	ns := mustCreate(t, app, "namespaces", map[string]any{"slug": "access-team", "kind": "shared", "credits": 10000000})
	owner, _ := app.FindFirstRecordByData("users", "handle", "erin")
	mustCreate(t, app, "namespace_members", map[string]any{"namespace": ns.Id, "user": owner.Id, "role": "owner"})
	for _, role := range []string{"admin", "developer", "viewer"} {
		user, err := newUser(t, app, "access-"+role)
		if err != nil {
			t.Fatal(err)
		}
		mustCreate(t, app, "namespace_members", map[string]any{"namespace": ns.Id, "user": user.Id, "role": role})
	}
	adminToken := userToken(t, app, "access-admin")
	devToken := userToken(t, app, "access-developer")
	viewerToken := userToken(t, app, "access-viewer")
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	pool := tierPool(app, tier)

	const services = "/api/collections/services/records"
	serviceBody := fmt.Sprintf(`{"namespace":%q,"name":"access-app","runtime":%q,"tier":%q,"type":"web","source_filename":"main.js","source_code":"console.log(1)","entrypoint":"bun main.js"`,
		ns.Id, svc.GetString("runtime"), tier.Id)
	activityCall(t, app, viewerToken, "POST", services, serviceBody+`}`, 400)
	activityCall(t, app, devToken, "POST", services, serviceBody+`,"port":8081}`, 403)
	activityCall(t, app, devToken, "POST", services, serviceBody+`,"additional_ports":[{"slot":1,"port":8082}]}`, 403)
	activityCall(t, app, devToken, "POST", services, serviceBody+`,"port":3000}`, 200)
	service, err := app.FindFirstRecordByData("services", "name", "access-app")
	if err != nil {
		t.Fatal(err)
	}
	path := services + "/" + service.Id
	activityCall(t, app, viewerToken, "PATCH", path, `{"entrypoint":"bun main.js"}`, 404)
	activityCall(t, app, devToken, "PATCH", path, `{"port":8081}`, 403)
	activityCall(t, app, devToken, "PATCH", path, `{"additional_ports":[{"slot":1,"port":8082}]}`, 403)
	activityCall(t, app, devToken, "PATCH", path, `{"type":"worker","port":0}`, 403)
	activityCall(t, app, adminToken, "PATCH", path, `{"port":8081,"additional_ports":[{"slot":1,"port":8082}]}`, 200)
	activityCall(t, app, devToken, "PATCH", path, `{"entrypoint":"bun run main.js"}`, 200)
	activityCall(t, app, devToken, "PATCH", path, `{"additional_ports":[{"slot":1,"port":8082,"label":"changed"}]}`, 403)

	const volumes = "/api/collections/volumes/records"
	volumeBody := fmt.Sprintf(`{"namespace":%q,"name":"access-volume","pool":%q,"size_mb":1024}`, ns.Id, pool)
	activityCall(t, app, viewerToken, "POST", volumes, volumeBody, 400)
	vol := mustCreate(t, app, "volumes", map[string]any{"namespace": ns.Id, "name": "access-volume", "pool": pool, "size_mb": 1024})
	activityCall(t, app, devToken, "PATCH", volumes+"/"+vol.Id, `{"name":"new-volume"}`, 403)
	activityCall(t, app, adminToken, "PATCH", volumes+"/"+vol.Id, `{"name":"new-volume"}`, 403)
	activityCall(t, app, devToken, "PATCH", volumes+"/"+vol.Id, `{"size_mb":2048}`, 200)
	activityCall(t, app, viewerToken, "POST", "/api/collections/networks/records",
		fmt.Sprintf(`{"namespace":%q,"name":"access-network","ip_range":"10.83.0.0/24"}`, ns.Id), 400)

	namespaceBody := activityCall(t, app, adminToken, "PATCH", "/api/collections/namespaces/records/"+ns.Id, `{"display_name":"Disallowed"}`, 200)
	if strings.Contains(string(namespaceBody), "display_name") || ns.Collection().Fields.GetByName("display_name") != nil {
		t.Fatal("namespace display name still exists")
	}
	viewer, err := app.FindFirstRecordByData("users", "handle", "access-viewer")
	if err != nil {
		t.Fatal(err)
	}
	account := "/api/collections/users/records/" + viewer.Id
	activityCall(t, app, viewerToken, "DELETE", account, "", 403)
	activityCall(t, app, viewerToken, "GET", account, "", 200)
	activityCall(t, app, superuserToken(t, app), "DELETE", account, "", 204)
}

func TestRuntimeRecordInternalsAreOperatorOnly(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	runtime, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	runtime.Set("shell", "/bin/private-shell")
	runtime.Set("rpc", "/bin/private-rpc")
	runtime.Set("envs", map[string]string{"RUNTIME_INTERNAL_CANARY": "value"})
	if err := app.Save(runtime); err != nil {
		t.Fatal(err)
	}
	token := userToken(t, app, "erin")
	const runtimes = "/api/collections/runtimes/records"
	activityCall(t, app, token, "GET", runtimes, "", 403)
	// API keys may view runtimes to show their names, so a user's lookup now fails the
	// view rule (404) instead of the superuser-only check (403). Either way it's refused.
	activityCall(t, app, token, "GET", runtimes+"/"+runtime.Id, "", 404)
	service := "/api/collections/services/records/" + svc.Id
	raw := activityCall(t, app, token, "GET", service+"?expand=runtime", "", 200)
	if strings.Contains(string(raw), "RUNTIME_INTERNAL_CANARY") || strings.Contains(string(raw), `"expand":{"runtime":`) {
		t.Fatal("operator runtime definition returned through a service relation")
	}
	activityCall(t, app, token, "GET", "/api/collections/services/records?filter=runtime.envs%20!%3D%20null", "", 400)
	// A key sees a runtime's name through a service, and none of its internals.
	key := issueKey(t, app, token, svc.GetString("namespace"), levelRead).Token
	activityCall(t, app, key, "GET", runtimes+"/"+runtime.Id, "", 403)
	raw = activityCall(t, app, key, "GET", service+"?expand=runtime&fields=*,expand.runtime.envs,expand.runtime.shell", "", 200)
	var expanded struct {
		Expand struct{ Runtime map[string]any }
	}
	if json.Unmarshal(raw, &expanded) != nil || len(expanded.Expand.Runtime) != 2 || expanded.Expand.Runtime["id"] != runtime.Id || expanded.Expand.Runtime["name"] == nil ||
		strings.Contains(string(raw), "RUNTIME_INTERNAL_CANARY") || strings.Contains(string(raw), "/bin/private-") {
		t.Fatalf("a key's runtime expansion must carry only its name: %s", raw)
	}
	raw = activityCall(t, app, token, "GET", "/api/platform/models", "", 200)
	models := string(raw)
	if !strings.Contains(models, `"rpc":true`) || !strings.Contains(models, `"shell":true`) ||
		strings.Contains(models, "/bin/private-") || strings.Contains(models, "RUNTIME_INTERNAL_CANARY") {
		t.Fatal("models should expose capabilities and omit runtime internals")
	}
	raw = activityCall(t, app, token, "GET", "/api/collections/tiers/records/"+svc.GetString("tier"), "", 200)
	if strings.Contains(string(raw), `"envs":`) || strings.Contains(string(raw), `"build_envs":`) {
		t.Fatal("public tier returned internal runtime defaults")
	}
}
