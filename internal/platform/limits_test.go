package platform

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func setConfig(t testing.TB, app core.App, key string, value any) {
	t.Helper()
	// The service and S3 domains are the test region's now.
	if field := map[string]string{"services.domain": "services_domain", "storage.domain": "s3_domain"}[key]; field != "" {
		r := testRegion(t, app)
		r.Set(field, value)
		if err := app.Save(r); err != nil {
			t.Fatal(err)
		}
		return
	}
	if rec, err := app.FindFirstRecordByFilter("platform_config", "key = {:k} && scope = 'global'", map[string]any{"k": key}); err == nil {
		rec.Set("value", value)
		if err := app.Save(rec); err != nil {
			t.Fatal(err)
		}
		return
	}
	mustCreate(t, app, "platform_config", map[string]any{"key": key, "scope": "global", "value": value})
}

func superuserToken(t testing.TB, app core.App) string {
	t.Helper()
	su := mustCreate(t, app, core.CollectionNameSuperusers, map[string]any{"email": "ops@example.com", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
	token, err := su.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// setDefaultLimits replaces the default namespace limits with the given keys' values.
func setDefaultLimits(t testing.TB, app core.App, limits map[string]any) {
	t.Helper()
	for _, key := range []string{limitCPUKey, limitMemoryKey, limitStorageKey, limitNetworksKey, limitPagesKey, limitRepoKey} {
		if rec, err := app.FindFirstRecordByFilter("platform_config", "key = {:k} && scope = 'global'", map[string]any{"k": key}); err == nil {
			if err := app.Delete(rec); err != nil {
				t.Fatal(err)
			}
		}
	}
	for key, value := range limits {
		setConfig(t, app, key, value)
	}
}

func TestDefaultLimitValues(t *testing.T) {
	app := newApp(t)
	for _, bad := range []struct {
		key   string
		value any
	}{{limitCPUKey, "lots"}, {limitCPUKey, -1}, {limitMemoryKey, 1.5}, {limitStorageKey, map[string]any{"mb": 1}}, {limitNetworksKey, 1.5}, {limitPagesKey, 1.5}, {limitRepoKey, 1.5}} {
		if _, err := create(t, app, "platform_config", map[string]any{"key": bad.key, "scope": "global", "value": bad.value}); err == nil {
			t.Errorf("%s = %v saved", bad.key, bad.value)
		}
	}
	setDefaultLimits(t, app, map[string]any{limitCPUKey: 0.5, limitStorageKey: 0})
	ns := mustCreate(t, app, "namespaces", map[string]any{"slug": "acme", "kind": "shared"})
	l := namespaceLimits(app, ns)
	if l.CPU == nil || *l.CPU != 0.5 || l.MemoryMB != nil || l.StorageMB == nil || *l.StorageMB != 0 {
		t.Fatalf("limits = %+v", l)
	}
}

func TestServiceLimits(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1) // 0.25 CPU and 256 MB a cell, in a personal namespace
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))

	setDefaultLimits(t, app, map[string]any{limitCPUKey: 0.5, limitMemoryKey: 1024})
	scale := func(cells int) error {
		t.Helper()
		s, _ := app.FindRecordById("services", svc.Id)
		s.Set("cell_count", cells)
		return app.Save(s)
	}
	if err := scale(2); err != nil {
		t.Fatalf("within the limit: %v", err)
	}
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	tier.Set("credits_per_hour", 1.5)
	if err := app.Save(tier); err != nil {
		t.Fatal(err)
	}
	if u, _ := namespaceUsage(app, ns.Id, "", ""); u.CreditsPerHour != 3 {
		t.Fatalf("credits per hour = %v, want 3", u.CreditsPerHour)
	}
	tier.Set("credits_per_hour", 0)
	if err := app.Save(tier); err != nil {
		t.Fatal(err)
	}
	if err := scale(3); err == nil || !strings.Contains(err.Error(), "0.5 vCPU in all") {
		t.Fatalf("over the CPU limit: %v", err)
	}

	// The namespace's own limit wins over the default, field by field.
	ns.Set("limit_cpu", 1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if err := scale(4); err != nil {
		t.Fatalf("raised CPU limit: %v", err)
	}
	if err := scale(5); err == nil || !strings.Contains(err.Error(), "1 vCPU in all") {
		t.Fatalf("over the raised limit: %v", err)
	}

	// Lowering a limit leaves what's running alone: an unchanged save and scaling down work.
	ns.Set("limit_cpu", 0.25)
	ns.Set("limit_memory_mb", 256)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	s, _ := app.FindRecordById("services", svc.Id)
	if err := app.Save(s); err != nil {
		t.Fatalf("unchanged save over the limit: %v", err)
	}
	if err := scale(3); err != nil {
		t.Fatalf("scaling down over the limit: %v", err)
	}

	// A stopped service takes nothing, and starting it again is checked.
	s, _ = app.FindRecordById("services", svc.Id)
	s.Set("desired_state", "stopped")
	if err := app.Save(s); err != nil {
		t.Fatal(err)
	}
	if u, _ := namespaceUsage(app, ns.Id, "", ""); u.CPU != 0 || u.MemoryMB != 0 {
		t.Fatalf("stopped service counted: %+v", u)
	}
	s, _ = app.FindRecordById("services", svc.Id)
	s.Set("desired_state", "running")
	if err := app.Save(s); err == nil || !strings.Contains(err.Error(), "0.25 vCPU in all") {
		t.Fatalf("starting over the limit: %v", err)
	}
	s.Set("cell_count", 1)
	if err := app.Save(s); err != nil {
		t.Fatalf("starting within the limit: %v", err)
	}

	// Memory is checked the same way.
	ns.Set("limit_cpu", 10)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if err := scale(2); err == nil || !strings.Contains(err.Error(), "256 MB of memory in all") {
		t.Fatalf("over the memory limit: %v", err)
	}

	// 0 goes back to the default (0.5 vCPU, 1 GB): 2 cells fit, 3 don't.
	ns.Set("limit_cpu", 0)
	ns.Set("limit_memory_mb", 0)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if err := scale(2); err != nil {
		t.Fatalf("within the default: %v", err)
	}
	if err := scale(3); err == nil || !strings.Contains(err.Error(), "0.5 vCPU in all") {
		t.Fatalf("over the default: %v", err)
	}

	// -1 allows none, even with no default; anything else below 0 is refused.
	setDefaultLimits(t, app, nil)
	ns.Set("limit_cpu", -1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if err := scale(3); err == nil || !strings.Contains(err.Error(), "0 vCPU in all") {
		t.Fatalf("grew with no CPU allowed: %v", err)
	}
	ns.Set("limit_cpu", -0.5)
	if err := app.Save(ns); err == nil {
		t.Fatal("a limit of -0.5 was saved")
	}
	ns.Set("limit_cpu", 0)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if err := scale(8); err != nil {
		t.Fatalf("limited with no default and no limit of its own: %v", err)
	}
}

func TestStorageLimits(t *testing.T) {
	app := newApp(t)
	svc, _, runner := deployFixture(t, app, 1)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	runner.Set("last_heartbeat", "2099-01-01 00:00:00.000Z")
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	pool := runner.GetString("pool")
	setDefaultLimits(t, app, map[string]any{limitStorageKey: 2048})

	a := mustCreate(t, app, "volumes", map[string]any{"namespace": ns.Id, "name": "a", "pool": pool, "size_mb": 1024})
	if _, err := create(t, app, "volumes", map[string]any{"namespace": ns.Id, "name": "b", "pool": pool, "size_mb": 1025}); err == nil || !strings.Contains(err.Error(), "2 GB of volumes in all") {
		t.Fatalf("over the storage limit: %v", err)
	}
	mustCreate(t, app, "volumes", map[string]any{"namespace": ns.Id, "name": "b", "pool": pool, "size_mb": 1024})
	a.Set("size_mb", 1025)
	if err := app.Save(a); err == nil {
		t.Fatal("grew a volume over the storage limit")
	}
}

func TestNetworkLimit(t *testing.T) {
	app := newApp(t)
	setDefaultLimits(t, app, map[string]any{limitNetworksKey: 1})
	ns := mustCreate(t, app, "namespaces", map[string]any{"slug": "acme", "kind": "shared"})
	mustCreate(t, app, "networks", map[string]any{"namespace": ns.Id, "name": "one", "ip_range": "10.10.0.0/16"})
	if _, err := create(t, app, "networks", map[string]any{"namespace": ns.Id, "name": "two", "ip_range": "10.20.0.0/16"}); err == nil || !strings.Contains(err.Error(), "can have 1 network") {
		t.Fatalf("a second network: %v", err)
	}

	ns.Set("limit_networks", 2)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, app, "networks", map[string]any{"namespace": ns.Id, "name": "two", "ip_range": "10.20.0.0/16"})

	blocked := mustCreate(t, app, "namespaces", map[string]any{"slug": "none", "kind": "shared", "limit_networks": -1})
	if _, err := create(t, app, "networks", map[string]any{"namespace": blocked.Id, "name": "one", "ip_range": "10.10.0.0/16"}); err == nil || !strings.Contains(err.Error(), "can't have a network") {
		t.Fatalf("a namespace that allows none: %v", err)
	}

	sys := mustCreate(t, app, "namespaces", map[string]any{"slug": "platform", "kind": "system"})
	mustCreate(t, app, "networks", map[string]any{"namespace": sys.Id, "name": "one", "ip_range": "10.10.0.0/16"})
	mustCreate(t, app, "networks", map[string]any{"namespace": sys.Id, "name": "two", "ip_range": "10.20.0.0/16"})
}

// granted turns creation off and lets alice create shared namespaces anyway.
func granted(factory func(bool) func(testing.TB) *tests.TestApp) func(testing.TB) *tests.TestApp {
	return func(t testing.TB) *tests.TestApp {
		app := factory(true)(t)
		alice, err := app.FindFirstRecordByData("users", "handle", "alice")
		if err != nil {
			t.Fatal(err)
		}
		alice.Set("namespace_creator", true)
		if err := app.Save(alice); err != nil {
			t.Fatal(err)
		}
		return app
	}
}

func TestNamespaceCreationAndQuota(t *testing.T) {
	const acme = "acmenamespace01" // a shared namespace alice owns
	headers := map[string]string{}
	opsHeaders := map[string]string{}
	outsiderHeaders := map[string]string{}
	factory := func(off bool) func(t testing.TB) *tests.TestApp {
		return func(t testing.TB) *tests.TestApp {
			app := newApp(t)
			alice, err := newUser(t, app, "alice")
			if err != nil {
				t.Fatal(err)
			}
			mustCreate(t, app, "namespaces", map[string]any{"id": acme, "slug": "acme", "kind": "shared"})
			if err := addMember(app, acme, alice.Id, "owner"); err != nil {
				t.Fatal(err)
			}
			if off {
				setConfig(t, app, userNamespacesKey, false)
			}
			if _, err := newUser(t, app, "carol"); err != nil {
				t.Fatal(err)
			}
			headers["Authorization"] = userToken(t, app, "alice")
			outsiderHeaders["Authorization"] = userToken(t, app, "carol")
			opsHeaders["Authorization"] = superuserToken(t, app)
			return app
		}
	}
	scenarios := []tests.ApiScenario{
		{
			Name:            "a user can't create a namespace while creation is off",
			Method:          http.MethodPost,
			URL:             "/api/collections/namespaces/records",
			Body:            strings.NewReader(`{"slug": "beta", "kind": "shared"}`),
			Headers:         headers,
			TestAppFactory:  factory(true),
			ExpectedStatus:  403,
			ExpectedContent: []string{"Creating namespaces is turned off"},
		},
		{
			Name:            "the console is told creation is off",
			Method:          http.MethodGet,
			URL:             "/api/platform/info",
			Headers:         headers,
			TestAppFactory:  factory(true),
			ExpectedStatus:  200,
			ExpectedContent: []string{`"namespace_creation":false`},
		},
		{
			Name:            "a granted user can create a namespace while creation is off",
			Method:          http.MethodPost,
			URL:             "/api/collections/namespaces/records",
			Body:            strings.NewReader(`{"slug": "beta", "kind": "shared"}`),
			Headers:         headers,
			TestAppFactory:  granted(factory),
			ExpectedStatus:  200,
			ExpectedContent: []string{`"slug":"beta"`},
		},
		{
			Name:            "the console tells a granted user that creation is on",
			Method:          http.MethodGet,
			URL:             "/api/platform/info",
			Headers:         headers,
			TestAppFactory:  granted(factory),
			ExpectedStatus:  200,
			ExpectedContent: []string{`"namespace_creation":true`},
		},
		{
			Name:            "an operator creates a namespace with its own limit",
			Method:          http.MethodPost,
			URL:             "/api/collections/namespaces/records",
			Body:            strings.NewReader(`{"slug": "beta", "kind": "shared", "limit_cpu": 4}`),
			Headers:         opsHeaders,
			TestAppFactory:  factory(true),
			ExpectedStatus:  200,
			ExpectedContent: []string{`"slug":"beta"`, `"limit_cpu":4`},
		},
		{
			Name:    "an operator makes a user an owner",
			Method:  http.MethodPost,
			URL:     "/api/collections/namespace_members/records",
			Body:    strings.NewReader(`{"namespace": "` + acme + `", "user": "bobbobbobbobbob", "role": "owner"}`),
			Headers: opsHeaders,
			TestAppFactory: func(t testing.TB) *tests.TestApp {
				app := factory(true)(t)
				col, _ := app.FindCollectionByNameOrId("users")
				bob := core.NewRecord(col)
				bob.Id = "bobbobbobbobbob"
				bob.SetEmail("bob@example.com")
				bob.SetPassword("0123456789abcdef")
				bob.Set("handle", "bob")
				bob.Set("name", "bob")
				if err := app.Save(bob); err != nil {
					t.Fatal(err)
				}
				return app
			},
			ExpectedStatus:  200,
			ExpectedContent: []string{`"role":"owner"`},
		},
		{
			Name:            "a user creating a namespace can't give it limits",
			Method:          http.MethodPost,
			URL:             "/api/collections/namespaces/records",
			Body:            strings.NewReader(`{"slug": "beta", "kind": "shared", "limit_cpu": 1000, "limit_storage_mb": -1, "limit_networks": 5, "limit_repo_mb": 99}`),
			Headers:         headers,
			TestAppFactory:  factory(false),
			ExpectedStatus:  200,
			ExpectedContent: []string{`"slug":"beta"`, `"limit_cpu":0`, `"limit_storage_mb":0`, `"limit_networks":0`, `"limit_repo_mb":0`},
		},
		{
			Name:            "a namespace owner can't change its limits",
			Method:          http.MethodPatch,
			URL:             "/api/collections/namespaces/records/" + acme,
			Body:            strings.NewReader(`{"limit_cpu": 1000}`),
			Headers:         headers,
			TestAppFactory:  factory(false),
			ExpectedStatus:  200,
			ExpectedContent: []string{`"limit_cpu":0`},
		},
		{
			Name:    "members see their namespace's limits and usage",
			Method:  http.MethodGet,
			URL:     "/api/namespaces/" + acme + "/usage",
			Headers: headers,
			TestAppFactory: func(t testing.TB) *tests.TestApp {
				app := factory(false)(t)
				setDefaultLimits(t, app, map[string]any{limitMemoryKey: 2048})
				return app
			},
			ExpectedStatus:  200,
			ExpectedContent: []string{`"limits":{"memory_mb":2048,"limit_build_seconds":300,"limit_build_mb":1024}`, `"used":{"cpu":0,"memory_mb":0,"storage_mb":0,"volume_used_bytes":0,"volume_snapshot_used_bytes":0,"networks":0,"pages":0,"credits_per_hour":0,"storage_credits_per_hour":0,"ondemand_estimated_credits_per_hour":0,"repo_mb":0}`},
		},
		{
			Name:            "outsiders don't",
			Method:          http.MethodGet,
			URL:             "/api/namespaces/" + acme + "/usage",
			Headers:         outsiderHeaders,
			TestAppFactory:  factory(false),
			ExpectedStatus:  404,
			ExpectedContent: []string{`"data":{}`},
		},
	}
	for _, s := range scenarios {
		s.Test(t)
	}
}

func TestTierDiskIO(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	tier.Set("disk_read_mbps", 20)
	tier.Set("disk_write_mbps", 10)
	if err := app.Save(tier); err != nil {
		t.Fatal(err)
	}
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cell, err := app.FindFirstRecordByData("cells", "service", svc.Id)
	if err != nil {
		t.Fatal(err)
	}
	var placed map[string]float64
	if err := json.Unmarshal([]byte(cell.GetString("placed_resources")), &placed); err != nil {
		t.Fatal(err)
	}
	if placed["disk_read_mbps"] != 20 || placed["disk_write_mbps"] != 10 {
		t.Fatalf("placed resources = %v", placed)
	}

	// The models endpoint shows them, so the console can say what a tier allows.
	tier.Set("disk_read_mbps", 0)
	if err := app.Save(tier); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(ModelTier{DiskWriteMBps: 10})
	if !strings.Contains(string(b), `"disk_write_mbps":10`) || strings.Contains(string(b), "disk_read_mbps") {
		t.Fatalf("model tier = %s", b)
	}
}

func TestTierTmpfs(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	if got := tmpfsMB(tier); got != 64 {
		t.Fatalf("quarter of 256 = %d, want 64", got)
	}
	tier.Set("memory_mb", 2048)
	if got := tmpfsMB(tier); got != 256 {
		t.Fatalf("cap = %d, want 256", got)
	}
	tier.Set("memory_mb", 3)
	if got := tmpfsMB(tier); got != 1 {
		t.Fatalf("small tier = %d, want 1", got)
	}
	tier.Set("memory_mb", 1024)
	tier.Set("tmpfs_mb", 400)
	if got := tmpfsMB(tier); got != 400 {
		t.Fatalf("override = %d, want 400", got)
	}
	if err := app.Save(tier); err != nil {
		t.Fatal(err)
	}
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cell, err := app.FindFirstRecordByData("cells", "service", svc.Id)
	if err != nil {
		t.Fatal(err)
	}
	var placed map[string]float64
	if err := json.Unmarshal([]byte(cell.GetString("placed_resources")), &placed); err != nil {
		t.Fatal(err)
	}
	if placed["tmpfs_mb"] != 400 || placed["memory_mb"] != 1024 {
		t.Fatalf("placed resources = %v", placed)
	}

	// Clearing the override returns to the formula. The memory cap is unchanged.
	tier.Set("tmpfs_mb", 0)
	if err := app.Save(tier); err != nil {
		t.Fatal(err)
	}
	if got := tmpfsMB(tier); got != 256 {
		t.Fatalf("cleared override = %d, want 256", got)
	}
}

func TestTierNetwork(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	tier.Set("net_up_mbps", 100)
	tier.Set("net_down_mbps", 40)
	if err := app.Save(tier); err != nil {
		t.Fatal(err)
	}
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cell, err := app.FindFirstRecordByData("cells", "service", svc.Id)
	if err != nil {
		t.Fatal(err)
	}
	var placed map[string]float64
	if err := json.Unmarshal([]byte(cell.GetString("placed_resources")), &placed); err != nil {
		t.Fatal(err)
	}
	if placed["net_up_mbps"] != 100 || placed["net_down_mbps"] != 40 {
		t.Fatalf("placed resources = %v", placed)
	}

	models, err := ListModels(app)
	if err != nil {
		t.Fatal(err)
	}
	var listed int
	for _, m := range models {
		for _, ti := range m.Tiers {
			if ti.ID != tier.Id {
				continue
			}
			listed++
			if ti.NetUpMbps != 100 || ti.NetDownMbps != 40 {
				t.Fatalf("model tier = %+v", ti)
			}
		}
	}
	if listed != 1 {
		t.Fatalf("tier listed %d times", listed)
	}

	// An empty direction is unlimited, and stays out of the models payload.
	b, _ := json.Marshal(ModelTier{NetDownMbps: 40})
	if !strings.Contains(string(b), `"net_down_mbps":40`) || strings.Contains(string(b), "net_up_mbps") {
		t.Fatalf("model tier = %s", b)
	}
}

func TestDeleteNamespace(t *testing.T) {
	const acme = "acmenamespace01"
	headers := map[string]string{}
	adminHeaders := map[string]string{}
	// alice owns acme, bob is an admin there. setup adds what's still in the namespace.
	factory := func(setup func(t testing.TB, app *tests.TestApp)) func(t testing.TB) *tests.TestApp {
		return func(t testing.TB) *tests.TestApp {
			app := newApp(t)
			alice, _ := newUser(t, app, "alice")
			bob, _ := newUser(t, app, "bob")
			mustCreate(t, app, "namespaces", map[string]any{"id": acme, "slug": "acme", "kind": "shared"})
			if err := addMember(app, acme, alice.Id, "owner"); err != nil {
				t.Fatal(err)
			}
			if err := addMember(app, acme, bob.Id, "admin"); err != nil {
				t.Fatal(err)
			}
			mustCreate(t, app, "networks", map[string]any{"namespace": acme, "name": "backend", "ip_range": "10.10.0.0/16"})
			if setup != nil {
				setup(t, app)
			}
			headers["Authorization"] = userToken(t, app, "alice")
			adminHeaders["Authorization"] = userToken(t, app, "bob")
			return app
		}
	}
	volume := func(state string) func(t testing.TB, app *tests.TestApp) {
		return func(t testing.TB, app *tests.TestApp) {
			pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "p", "cpu_overcommit": 1, "memory_overcommit": 1})
			runner := mustCreate(t, app, "runners", map[string]any{"name": "r1", "pool": pool.Id, "status": "ready", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef", "last_heartbeat": types.NowDateTime()})
			v := mustCreate(t, app, "volumes", map[string]any{"namespace": acme, "name": "data", "pool": pool.Id, "size_mb": 512, "runner": runner.Id})
			if state != "" {
				v, _ = app.FindRecordById("volumes", v.Id)
				v.Set("desired_state", state)
				if err := app.Save(v); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	scenarios := []tests.ApiScenario{
		{
			Name: "an owner deletes an empty namespace, its networks and memberships with it", Method: http.MethodDelete,
			URL: "/api/collections/namespaces/records/" + acme, Headers: headers, TestAppFactory: factory(nil), ExpectedStatus: 204,
			AfterTestFunc: func(t testing.TB, app *tests.TestApp, res *http.Response) {
				for _, c := range []string{"networks", "namespace_members"} {
					if n, _ := app.CountRecords(c, dbx.HashExp{"namespace": acme}); n != 0 {
						t.Errorf("%d %s left", n, c)
					}
				}
			},
		},
		{
			Name: "an admin can't", Method: http.MethodDelete, URL: "/api/collections/namespaces/records/" + acme,
			Headers: adminHeaders, TestAppFactory: factory(nil), ExpectedStatus: 403, ExpectedContent: []string{"Only an owner"},
		},
		{
			Name: "not while it has volumes", Method: http.MethodDelete, URL: "/api/collections/namespaces/records/" + acme,
			Headers: headers, TestAppFactory: factory(volume("")), ExpectedStatus: 400, ExpectedContent: []string{"volumes first"},
		},
		{
			Name: "or while they're still being deleted", Method: http.MethodDelete, URL: "/api/collections/namespaces/records/" + acme,
			Headers: headers, TestAppFactory: factory(volume("deleted")), ExpectedStatus: 400, ExpectedContent: []string{"still being deleted"},
		},
		{
			Name: "a personal namespace can't be deleted", Method: http.MethodDelete, URL: "/api/collections/namespaces/records/{alice}",
			Headers: headers, ExpectedStatus: 404, ExpectedContent: []string{`"status":404`}, // its rule only lets shared namespaces be deleted
			TestAppFactory: factory(nil),
		},
	}
	for _, s := range scenarios {
		if strings.Contains(s.URL, "{alice}") {
			url, build := s.URL, s.TestAppFactory
			s.TestAppFactory = func(t testing.TB) *tests.TestApp {
				app := build(t)
				alice, _ := app.FindFirstRecordByData("users", "handle", "alice")
				ns, _ := app.FindFirstRecordByData("namespaces", "personal_for", alice.Id)
				s.URL = strings.ReplaceAll(url, "{alice}", ns.Id)
				return app
			}
		}
		s.Test(t)
	}

	// With a service: refused until it's gone.
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if msg := namespaceDeleteBlocker(app, ns.Id); !strings.Contains(msg, "services first") {
		t.Fatalf("blocker with a service = %q", msg)
	}
}

func TestRepoQuota(t *testing.T) {
	app := newApp(t)
	svc, current, runner := deployFixture(t, app, 1)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if got := namespaceLimits(app, ns).RepoQuotaMB; got != nil {
		t.Fatalf("unset quota = %v", *got)
	}
	setDefaultLimits(t, app, map[string]any{limitRepoKey: 2048})
	if got := namespaceLimits(app, ns).RepoQuotaMB; got == nil || *got != 2048 {
		t.Fatalf("default quota = %v", got)
	}
	ns.Set("limit_repo_mb", -1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if got := namespaceLimits(app, ns).RepoQuotaMB; got == nil || *got != 0 {
		t.Fatalf("quota of none = %v", got)
	}
	before := revision(t, app)
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	ns.Set("limit_repo_mb", 512)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if revision(t, app) != before+1 {
		t.Fatal("changing the repository cap did not wake runners")
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	ns.Set("credits", 1000)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if revision(t, app) != before+1 {
		t.Fatal("an unrelated namespace edit woke runners")
	}
	if got := namespaceLimits(app, ns).RepoQuotaMB; got == nil || *got != 512 {
		t.Fatalf("namespace quota = %v", got)
	}
	if b := repoQuotaBytes(namespaceLimits(app, ns).RepoQuotaMB); b == nil || *b != 512<<20 {
		t.Fatalf("quota bytes = %v", b)
	}

	runner.Set("repo_usage", map[string]any{ns.Id: map[string]any{"used": 1500000, "services": map[string]int64{svc.Id: 1400000}}})
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	u, err := namespaceUsage(app, ns.Id, "", "")
	if err != nil || u.RepoMB != 2 || len(u.Repos) != 1 || u.Repos[0].ServiceID != svc.Id || u.Repos[0].Bytes != 1400000 {
		t.Fatalf("repo usage = %+v, %v", u, err)
	}
	runner.Set("status", "dead")
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	if u, err := namespaceUsage(app, ns.Id, "", ""); err != nil || u.RepoMB != 0 {
		t.Fatalf("a dead runner still counted: %+v, %v", u, err)
	}

	// The running release's checkout stays. A finished release nothing mounts is dropped.
	// One that is still being prepared stays too.
	if err := setRelease(app, svc.Id, current); err != nil {
		t.Fatal(err)
	}
	current.Set("dataset", "keep")
	current.Set("tree", current.Id)
	if err := app.Save(current); err != nil {
		t.Fatal(err)
	}
	old := mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": ns.Id, "version": 2, "status": "ready", "runner": runner.Id, "dataset": "keep"})
	old.Set("tree", old.Id)
	if err := app.Save(old); err != nil {
		t.Fatal(err)
	}
	preparing := mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": ns.Id, "version": 3, "status": "checking_out", "runner": runner.Id, "dataset": "keep"})
	if err := retireReleaseDatasets(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	current, _ = app.FindRecordById("releases", current.Id)
	old, _ = app.FindRecordById("releases", old.Id)
	preparing, _ = app.FindRecordById("releases", preparing.Id)
	if current.GetString("dataset") != "keep" || preparing.GetString("dataset") != "keep" || old.GetString("dataset") != "drop" {
		t.Fatalf("datasets = current %s, preparing %s, old %s", current.GetString("dataset"), preparing.GetString("dataset"), old.GetString("dataset"))
	}
}

// Pages count against the namespace's page limit and usage like networks.
func TestPageUsageCounts(t *testing.T) {
	app, ns, region, _, _ := pagesFixture(t)
	newPage(t, app, ns, region, "one", "")
	newPage(t, app, ns, region, "two", "")
	if u, err := namespaceUsage(app, ns.Id, "", ""); err != nil || u.Pages != 2 {
		t.Fatalf("usage pages = %d, %v", u.Pages, err)
	}
	setConfig(t, app, limitPagesKey, 3)
	if l := namespaceLimits(app, ns); l.Pages == nil || *l.Pages != 3 {
		t.Fatalf("default pages limit = %+v", l.Pages)
	}
	ns.Set("limit_pages", 1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if l := namespaceLimits(app, ns); l.Pages == nil || *l.Pages != 1 {
		t.Fatalf("namespace pages limit = %+v", l.Pages)
	}
}
