package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/filesystem"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/api"
	_ "angelcloud/backend/internal/migrations"
)

func newApp(t testing.TB) *tests.TestApp {
	t.Helper()
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	Register(app)
	t.Cleanup(app.Cleanup)
	return app
}

func create(t testing.TB, app core.App, collection string, fields map[string]any) (*core.Record, error) {
	t.Helper()
	// Tests say which runner pool a tier is on; each pool gets one tier group for its tiers.
	if pool, ok := fields["pool"].(string); ok && collection == "tiers" {
		fields = maps.Clone(fields)
		delete(fields, "pool")
		fields["group"] = poolGroup(t, app, pool).Id
	}
	// Pools, edges and networks are in the test region unless a test names one.
	if _, ok := fields["region"]; !ok && (collection == "runner_pools" || collection == "edges" || collection == "networks") {
		fields = maps.Clone(fields)
		fields["region"] = testRegion(t, app).Id
	}
	col, err := app.FindCollectionByNameOrId(collection)
	if err != nil {
		t.Fatal(err)
	}
	r := core.NewRecord(col)
	for k, v := range fields {
		r.Set(k, v)
	}
	return r, app.Save(r)
}

// storageDomainKey is what tests call the S3 domain in setConfig; it's the test region's.
const storageDomainKey = "storage.domain"

// testRegion is the region tests' pools, edges and networks are in, created on first use.
func testRegion(t testing.TB, app core.App) *core.Record {
	t.Helper()
	if r, err := app.FindFirstRecordByData("regions", "name", "test1"); err == nil {
		return r
	}
	col, err := app.FindCollectionByNameOrId("regions")
	if err != nil {
		t.Fatal(err)
	}
	r := core.NewRecord(col)
	r.Load(map[string]any{"name": "test1", "display_name": "Test", "country": "SG", "services_domain": "apps.test", "enabled": true})
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	// Read back, so the record's original is the saved one.
	saved, err := app.FindRecordById("regions", r.Id)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

// poolGroup is the tier group tests use for a runner pool's tiers, created on first use.
func poolGroup(t testing.TB, app core.App, pool string) *core.Record {
	t.Helper()
	if g, err := app.FindFirstRecordByData("tier_groups", "pool", pool); err == nil {
		return g
	}
	return mustCreate(t, app, "tier_groups", map[string]any{"name": "g" + pool, "pool": pool})
}

func mustCreate(t testing.TB, app core.App, collection string, fields map[string]any) *core.Record {
	t.Helper()
	r, err := create(t, app, collection, fields)
	if err != nil {
		t.Fatalf("create %s: %v", collection, err)
	}
	return r
}

func newUser(t testing.TB, app core.App, handle string) (*core.Record, error) {
	t.Helper()
	col, _ := app.FindCollectionByNameOrId("users")
	u := core.NewRecord(col)
	u.SetEmail(handle + "@example.com")
	u.SetPassword("correct horse battery")
	u.Set("handle", handle)
	u.Set("name", handle)
	u.Set("approved", true) // only approved users create anything; see TestUnapprovedUsers
	return u, app.Save(u)
}

func revision(t testing.TB, app core.App) int64 {
	t.Helper()
	rev, err := CurrentRevision(app)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

func TestPersonalNamespace(t *testing.T) {
	app := newApp(t)
	u, err := newUser(t, app, "alice")
	if err != nil {
		t.Fatal(err)
	}
	ns, err := app.FindFirstRecordByData("namespaces", "personal_for", u.Id)
	if err != nil {
		t.Fatal("no personal namespace:", err)
	}
	if ns.GetString("slug") != "alice" || ns.GetString("kind") != "personal" {
		t.Errorf("got slug %q kind %q", ns.GetString("slug"), ns.GetString("kind"))
	}
	for _, f := range roleFields {
		if !slices.Contains(ns.GetStringSlice(f), u.Id) {
			t.Errorf("%s doesn't contain the owner", f)
		}
	}
	if !isRole(app, ns.Id, u.Id, "owner") {
		t.Error("the user isn't the owner")
	}
}

func TestHandlesAndSlugsShareOneNameSpace(t *testing.T) {
	app := newApp(t)
	mustCreate(t, app, "namespaces", map[string]any{"slug": "acme", "kind": "shared"})
	if _, err := newUser(t, app, "acme"); err == nil {
		t.Fatal("a handle equal to an existing namespace slug was accepted")
	}
	// The failed user must not exist either: both are one transaction.
	if _, err := app.FindFirstRecordByData("users", "handle", "acme"); err == nil {
		t.Fatal("the user was saved without its personal namespace")
	}
}

func TestReservedNames(t *testing.T) {
	app := newApp(t)
	for _, h := range []string{"admin", "system"} {
		if _, err := newUser(t, app, h); err == nil {
			t.Errorf("reserved handle %q was accepted", h)
		}
	}
	// Names starting with "angel" aren't reserved.
	for _, h := range []string{"angel", "angela"} {
		if _, err := newUser(t, app, h); err != nil {
			t.Errorf("handle %q was refused: %v", h, err)
		}
	}
	if _, err := create(t, app, "namespaces", map[string]any{"slug": "www", "kind": "shared"}); err == nil {
		t.Error("reserved namespace slug was accepted")
	}
}

func TestRolesFollowMemberships(t *testing.T) {
	app := newApp(t)
	owner, _ := newUser(t, app, "owner")
	dev, _ := newUser(t, app, "dev")
	viewer, _ := newUser(t, app, "viewer")
	ns := mustCreate(t, app, "namespaces", map[string]any{"slug": "team", "kind": "shared"})
	mustCreate(t, app, "namespace_members", map[string]any{"namespace": ns.Id, "user": owner.Id, "role": "owner"})
	devMember := mustCreate(t, app, "namespace_members", map[string]any{"namespace": ns.Id, "user": dev.Id, "role": "developer"})
	mustCreate(t, app, "namespace_members", map[string]any{"namespace": ns.Id, "user": viewer.Id, "role": "viewer"})

	ns, _ = app.FindRecordById("namespaces", ns.Id)
	if got := ns.GetStringSlice("readers"); len(got) != 3 {
		t.Errorf("readers = %v, want 3 users", got)
	}
	writers := ns.GetStringSlice("writers")
	if !slices.Contains(writers, dev.Id) || slices.Contains(writers, viewer.Id) {
		t.Errorf("writers = %v, want the developer and not the viewer", writers)
	}
	if admins := ns.GetStringSlice("admins"); !slices.Equal(admins, []string{owner.Id}) {
		t.Errorf("admins = %v, want only the owner", admins)
	}

	if err := app.Delete(devMember); err != nil {
		t.Fatal(err)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	if slices.Contains(ns.GetStringSlice("writers"), dev.Id) {
		t.Error("removed member is still a writer")
	}
}

func TestRevisionBumps(t *testing.T) {
	app := newApp(t)
	start := revision(t, app)

	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	if revision(t, app) != start+1 {
		t.Fatalf("creating a pool didn't bump the revision")
	}

	col, _ := app.FindCollectionByNameOrId("runners")
	r := core.NewRecord(col)
	r.Set("name", "vm1")
	r.SetPassword("0123456789abcdef")
	r.Set("pool", pool.Id)
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	afterRunner := revision(t, app)

	// Updates go through freshly fetched records, as API requests do.
	r, _ = app.FindRecordById("runners", r.Id)
	r.Set("last_heartbeat", "2026-10-31 10:00:00.000Z")
	r.Set("applied_revision", 7)
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	if revision(t, app) != afterRunner {
		t.Error("a heartbeat-only update bumped the revision")
	}

	r, _ = app.FindRecordById("runners", r.Id)
	r.Set("jail_subnet", "100.96.1.0/24")
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	if revision(t, app) != afterRunner+1 {
		t.Error("a real runner change didn't bump the revision")
	}

	// Users and memberships don't affect runners.
	before := revision(t, app)
	if _, err := newUser(t, app, "carol"); err != nil {
		t.Fatal(err)
	}
	if revision(t, app) != before {
		t.Error("creating a user bumped the revision")
	}
}

func TestRuntimeVersionsQueueOnDefinitionChange(t *testing.T) {
	app := newApp(t)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	rt := mustCreate(t, app, "runtimes", map[string]any{
		"name": "none", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true,
	})
	versions := func() []*core.Record {
		vs, err := app.FindAllRecords("runtime_versions", dbx.HashExp{"runtime": rt.Id})
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	if vs := versions(); len(vs) != 1 || vs[0].GetString("status") != "queued" || vs[0].GetInt("version") != 1 {
		t.Fatalf("want one queued v1, got %d versions", len(vs))
	}
	hash := rt.GetString("definition_hash")

	rt.Set("envs", map[string]string{"LANG": "C.UTF-8"})
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	if rt.GetString("definition_hash") != hash || len(versions()) != 1 {
		t.Error("changing envs changed the definition or queued a build")
	}

	rt.Set("required_envs", map[string]any{"POSTGRES_PASSWORD": map[string]any{"secret": true, "description": "Superuser password"}})
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	if rt.GetString("definition_hash") != hash || len(versions()) != 1 {
		t.Error("changing required_envs changed the definition or queued a build")
	}
	for _, bad := range []string{
		`{"PORT": {"secret": true}}`,
		`{"LANG": {"secret": false}}`,
		`{"POSTGRES_PASSWORD": {"secret": true, "hint": "no"}}`,
		`["POSTGRES_PASSWORD"]`,
		`{"POSTGRES_USER": {"default": "   "}}`,
	} {
		rt.Set("required_envs", bad)
		if err := app.Save(rt); err == nil {
			t.Errorf("accepted required_envs %s", bad)
		}
	}
	rt.Set("required_envs", map[string]any{"POSTGRES_USER": map[string]any{"default": strings.Repeat("a", 65537)}})
	if err := app.Save(rt); err == nil {
		t.Error("accepted a default longer than an environment value")
	}
	rt.Set("required_envs", map[string]any{"POSTGRES_PASSWORD": map[string]any{"secret": true, "immutable": true}, "POSTGRES_USER": map[string]any{"default": "postgres", "description": "Database role"}})
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}

	rt.Set("requirements", map[string]any{"private_network": true, "services": []any{map[string]any{"runtime": "mariadb"}}})
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	if rt.GetString("definition_hash") != hash || len(versions()) != 1 {
		t.Error("changing requirements changed the definition or queued a build")
	}
	for _, bad := range []string{
		`{"private_network": true, "services": [{"runtime": "mariadb", "port": 3306}]}`,
		`{"services": [{"runtime": "mariadb"}]}`,
		`{"private_network": true, "services": [{"runtime": ""}]}`,
		`{"private_network": true, "services": [{"runtime": "mariadb"}, {"runtime": "mariadb"}]}`,
		`{"private_network": true, "note": "x"}`,
		`[]`,
	} {
		rt.Set("requirements", bad)
		if err := app.Save(rt); err == nil {
			t.Errorf("accepted requirements %s", bad)
		}
	}
	rt.Set("requirements", map[string]any{"private_network": false, "services": []any{}})
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	if !fieldBlank(rt, "requirements") {
		t.Fatalf("inactive requirements stored as %s", rt.GetString("requirements"))
	}

	rt.Set("packages", []string{"ca_root_nss"})
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	if rt.GetString("definition_hash") == hash || len(versions()) != 2 {
		t.Error("changing packages didn't queue a new version")
	}

	rt.Set("base_packages", []string{})
	if err := app.Save(rt); err == nil {
		t.Error("a runtime without base packages was accepted")
	}
}

func TestRuntimeRebuildQueuesAgain(t *testing.T) {
	app := newApp(t)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	rt := mustCreate(t, app, "runtimes", map[string]any{
		"name": "none", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true,
	})
	versions := func() []*core.Record {
		vs, err := app.FindAllRecords("runtime_versions", dbx.HashExp{"runtime": rt.Id})
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	vs := versions()
	if len(vs) != 1 {
		t.Fatalf("want one queued version, got %d", len(vs))
	}
	// A finished build of the current definition would otherwise leave rebuild a no-op.
	vs[0].Set("status", "ready")
	if err := app.Save(vs[0]); err != nil {
		t.Fatal(err)
	}

	hash := rt.GetString("definition_hash")
	rt.Set("rebuild", true)
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	if rt.GetBool("rebuild") {
		t.Error("rebuild stayed true after the save")
	}
	vs = versions()
	if len(vs) != 2 {
		t.Fatalf("rebuild queued %d versions, want 2", len(vs))
	}
	if vs[1].GetInt("version") != 2 || vs[1].GetString("definition_hash") != hash || vs[1].GetString("status") != "queued" {
		t.Errorf("rebuild queued v%d %s %s", vs[1].GetInt("version"), vs[1].GetString("definition_hash"), vs[1].GetString("status"))
	}

	// A queued rebuild is not repeated while it is still building.
	rt.Set("rebuild", true)
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	if vs = versions(); len(vs) != 2 {
		t.Errorf("rebuild queued %d versions while one was pending, want 2", len(vs))
	}
}

func TestPlatformConfigSchema(t *testing.T) {
	app := newApp(t)
	schema := `{"type": "integer", "minimum": 1}`
	if _, err := create(t, app, "platform_config", map[string]any{"key": "runner.max_builds", "scope": "global", "schema": schema, "value": 0}); err == nil {
		t.Fatal("a value violating its schema was accepted")
	}
	c := mustCreate(t, app, "platform_config", map[string]any{"key": "runner.max_builds", "scope": "global", "schema": schema, "value": 2})
	c, _ = app.FindRecordById("platform_config", c.Id)
	c.Set("value", 3)
	if err := app.Save(c); err != nil {
		t.Fatal(err)
	}
	if c.GetInt("version") != 2 {
		t.Errorf("version = %d, want 2", c.GetInt("version"))
	}
}

func TestServiceNeedsRuntimeInTierPool(t *testing.T) {
	app := newApp(t)
	u, _ := newUser(t, app, "dana")
	ns, _ := app.FindFirstRecordByData("namespaces", "personal_for", u.Id)
	arm := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	x86 := mustCreate(t, app, "runner_pools", map[string]any{"name": "x86-64", "cpu_overcommit": 1, "memory_overcommit": 1})
	tier := mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "pool": arm.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true})
	rt := mustCreate(t, app, "runtimes", map[string]any{"name": "none", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{x86.Id}, "enabled": true})

	svc := map[string]any{"namespace": ns.Id, "name": "hello", "type": "web", "repo_url": "https://example.com/hello.git",
		"runtime": rt.Id, "entrypoint": "./bin/hello", "tier": tier.Id}
	if _, err := create(t, app, "services", svc); err == nil || !strings.Contains(err.Error(), "pool") {
		t.Fatalf("a runtime outside the tier's pool was accepted: %v", err)
	}

	rt.Set("pools", []string{x86.Id, arm.Id})
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	s := mustCreate(t, app, "services", svc)
	if s.GetString("ref") != "master" || s.GetInt("port") != 3000 || s.GetInt("cell_count") != 1 {
		t.Errorf("defaults not applied: ref=%q port=%d cells=%d", s.GetString("ref"), s.GetInt("port"), s.GetInt("cell_count"))
	}
}

func TestRegisterRunnerAndSnapshot(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	Register(app)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 4, "memory_overcommit": 1})
	mustCreate(t, app, "pool_join_tokens", map[string]any{"pool": pool.Id, "token_hash": HashToken("join-me")})
	mustCreate(t, app, "platform_config", map[string]any{"key": "zfs.prefix", "scope": "global", "value": "zroot/angelcloud"})
	resp, err := enrollRunner(context.Background(), app, api.RegisterRequest{
		Token: "join-me", Name: "vm1", MachineArch: "aarch64", OSVersion: 1501000,
		CPUCount: 2, MemoryBytes: 4294967296, PrivateAddress: "192.168.64.10",
	})
	if err != nil || resp.Name != "vm1" || resp.Secret == "" {
		t.Fatal(err, resp)
	}
	runner, err := app.FindFirstRecordByData("runners", "name", "vm1")
	if err != nil {
		t.Fatal(err)
	}
	if runner.GetString("jail_subnet") != "100.96.1.0/24" {
		t.Errorf("jail_subnet = %q", runner.GetString("jail_subnet"))
	}
	if runner.GetFloat("allocatable_cpu") != 8 || runner.GetInt("allocatable_memory") != 4294967296 {
		t.Errorf("allocatable = %v CPU, %v bytes", runner.GetFloat("allocatable_cpu"), runner.GetInt("allocatable_memory"))
	}
	token, _ := app.FindFirstRecordByData("pool_join_tokens", "token_hash", HashToken("join-me"))
	if token.GetString("used_by") != runner.Id {
		t.Error("the token wasn't marked as used")
	}
	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Runner.JailSubnet != "100.96.1.0/24" {
		t.Errorf("runner in snapshot = %+v", snap.Runner)
	}
	if string(snap.Config["zfs.prefix"]) != `"zroot/angelcloud"` {
		t.Errorf("config in snapshot = %s", snap.Config["zfs.prefix"])
	}
	if rev, _ := CurrentRevision(app); snap.Revision != rev {
		t.Errorf("snapshot revision %d, current %d", snap.Revision, rev)
	}

	used, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(used.Cleanup)
	Register(used)
	usedPool := mustCreate(t, used, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	usedRunner := mustCreate(t, used, "runners", map[string]any{"name": "vm1", "pool": usedPool.Id, "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
	mustCreate(t, used, "pool_join_tokens", map[string]any{"pool": usedPool.Id, "token_hash": HashToken("join-me"), "used_by": usedRunner.Id})
	if _, err = enrollRunner(context.Background(), used, api.RegisterRequest{Token: "join-me", Name: "vm2", MachineArch: "aarch64"}); err == nil || !strings.Contains(err.Error(), "Unknown or used join token") {
		t.Fatal(err)
	}

	wrong, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wrong.Cleanup)
	Register(wrong)
	arm := mustCreate(t, wrong, "runner_pools", map[string]any{"name": "arm", "cpu_overcommit": 1, "memory_overcommit": 1})
	mustCreate(t, wrong, "runners", map[string]any{"name": "vm1", "pool": arm.Id, "machine_arch": "aarch64", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
	mustCreate(t, wrong, "pool_join_tokens", map[string]any{"pool": arm.Id, "token_hash": HashToken("join-me-too")})
	if _, err = enrollRunner(context.Background(), wrong, api.RegisterRequest{Token: "join-me-too", Name: "vm3", MachineArch: "amd64"}); err == nil || !strings.Contains(err.Error(), "This pool's runners are aarch64") {
		t.Fatal(err)
	}
}

// userToken issues an auth token for the user with the given handle.
func userToken(t testing.TB, app core.App, handle string) string {
	t.Helper()
	u, err := app.FindFirstRecordByData("users", "handle", handle)
	if err != nil {
		t.Fatal(err)
	}
	token, err := u.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestAccessRules(t *testing.T) {
	headers := map[string]string{}
	var bobNamespace string
	factory := func(t testing.TB) *tests.TestApp {
		app := newApp(t)
		if _, err := newUser(t, app, "alice"); err != nil {
			t.Fatal(err)
		}
		bob, err := newUser(t, app, "bob")
		if err != nil {
			t.Fatal(err)
		}
		ns, _ := app.FindFirstRecordByData("namespaces", "personal_for", bob.Id)
		bobNamespace = ns.Id
		headers["Authorization"] = userToken(t, app, "alice")
		return app
	}
	scenarios := []tests.ApiScenario{
		{
			Name:            "a user lists only their own namespaces",
			Method:          http.MethodGet,
			URL:             "/api/collections/namespaces/records",
			Headers:         headers,
			TestAppFactory:  factory,
			ExpectedStatus:  200,
			ExpectedContent: []string{`"slug":"alice"`, `"totalItems":1`},
		},
		{
			Name:            "a user can't create a service in someone else's namespace",
			Method:          http.MethodPost,
			URL:             "/api/collections/services/records",
			Headers:         headers,
			TestAppFactory:  factory,
			ExpectedStatus:  400,
			ExpectedContent: []string{"Failed to create record."},
		},
		{
			Name:            "creating a shared namespace makes the creator its owner",
			Method:          http.MethodPost,
			URL:             "/api/collections/namespaces/records",
			Body:            strings.NewReader(`{"slug": "acme", "kind": "shared", "admins": ["somebody-else"]}`),
			Headers:         headers,
			TestAppFactory:  factory,
			ExpectedStatus:  200,
			ExpectedContent: []string{`"slug":"acme"`},
			AfterTestFunc: func(t testing.TB, app *tests.TestApp, res *http.Response) {
				ns, err := app.FindFirstRecordByData("namespaces", "slug", "acme")
				if err != nil {
					t.Fatal(err)
				}
				alice, _ := app.FindFirstRecordByData("users", "handle", "alice")
				if !slices.Equal(ns.GetStringSlice("admins"), []string{alice.Id}) || !isRole(app, ns.Id, alice.Id, "owner") {
					t.Errorf("admins = %v, want only alice as owner", ns.GetStringSlice("admins"))
				}
			},
		},
		{
			Name:            "a user can't create a personal namespace",
			Method:          http.MethodPost,
			URL:             "/api/collections/namespaces/records",
			Body:            strings.NewReader(`{"slug": "evil", "kind": "personal"}`),
			Headers:         headers,
			TestAppFactory:  factory,
			ExpectedStatus:  400,
			ExpectedContent: []string{"Failed to create record."},
		},
	}
	for i := range scenarios {
		if scenarios[i].Name == "a user can't create a service in someone else's namespace" {
			s := &scenarios[i]
			s.TestAppFactory = func(t testing.TB) *tests.TestApp {
				app := factory(t)
				pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
				tier := mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "pool": pool.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true})
				rt := mustCreate(t, app, "runtimes", map[string]any{"name": "none", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true})
				s.Body = strings.NewReader(`{"namespace": "` + bobNamespace + `", "name": "sneaky", "type": "web", "repo_url": "https://example.com/x.git",
					"runtime": "` + rt.Id + `", "entrypoint": "./x", "tier": "` + tier.Id + `"}`)
				return app
			}
		}
		scenarios[i].Test(t)
	}
}

// deployFixture sets up a user, pool, tier, runtime, runner and a web service with a ready release.
func deployFixture(t testing.TB, app *tests.TestApp, cells int) (svc, rel, runner *core.Record) {
	t.Helper()
	u, _ := newUser(t, app, "erin")
	ns, _ := app.FindFirstRecordByData("namespaces", "personal_for", u.Id)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	tier := mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "pool": pool.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true})
	rt := mustCreate(t, app, "runtimes", map[string]any{"name": "none", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true, "envs": map[string]string{"LANG": "C.UTF-8", "GREETING": "from the runtime"}})
	runner = mustCreate(t, app, "runners", map[string]any{"name": "vm1", "pool": pool.Id, "status": "ready", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
	svc = mustCreate(t, app, "services", map[string]any{"namespace": ns.Id, "name": "hello", "type": "web",
		"repo_url": "https://git.example.com/hello.git", "runtime": rt.Id, "entrypoint": "./bin/hello", "tier": tier.Id, "cell_count": cells})
	v, _ := app.FindFirstRecordByData("runtime_versions", "runtime", rt.Id)
	rel = mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": ns.Id, "version": 1, "status": "ready", "runner": runner.Id, "commit_sha": "abc123", "port": 3000, "runtime_version": v.Id})
	return svc, rel, runner
}

func setCellState(t *testing.T, app core.App, c *core.Record, state, ip string) {
	t.Helper()
	c, _ = app.FindRecordById("cells", c.Id)
	c.Set("actual_state", state)
	c.Set("ip", ip)
	if state == "running" {
		c.Set("ready_at", "2026-10-31 12:00:00.000Z")
	}
	if err := app.Save(c); err != nil {
		t.Fatal(err)
	}
}

// A new release: every slot gets a new cell, and the old cell stays until its replacement is healthy.

// Scaling down stops the cells above the count.

// Status reports from runners don't give runners a new revision.

// process/admin output and one centralized access file

// Services without a running cell still get their identity before Caddy emits the 503.

// The seeded unavailable page is served by the servers' error routes.

func routeHandlerNames(t *testing.T, raw []byte, routeID string) []string {
	t.Helper()
	var doc struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []struct {
						ID     string            `json:"@id"`
						Handle []json.RawMessage `json:"handle"`
					} `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, server := range doc.Apps.HTTP.Servers {
		for _, route := range server.Routes {
			if route.ID != routeID {
				continue
			}
			names := make([]string, len(route.Handle))
			for i, h := range route.Handle {
				var m map[string]any
				if err := json.Unmarshal(h, &m); err != nil {
					t.Fatal(err)
				}
				names[i] = fmt.Sprint(m["handler"])
			}
			return names
		}
	}
	t.Fatalf("route %s not found", routeID)
	return nil
}

func TestEdgeConfigDefaults(t *testing.T) {
	app := newApp(t)
	edge := kproxyEdge(t, app)
	edge.Set("traffic_capabilities", []string{"crowdsec_ip", "appsec"})
	if err := app.Save(edge); err != nil {
		t.Fatal(err)
	}
	svc, _, _ := deployFixture(t, app, 1)
	waf := mustCreate(t, app, "edge_configs", map[string]any{
		"name": "waf", "kind": "appsec", "default_enabled": true,
		"config": map[string]any{"failure_action": "allow"},
	})
	svc, _ = app.FindRecordById("services", svc.Id)
	if !slices.Contains(svc.GetStringSlice("edge_configs"), waf.Id) {
		t.Fatal("a new default config was not attached to existing services")
	}
	off := mustCreate(t, app, "edge_configs", map[string]any{
		"name": "off", "kind": "crowdsec_ip", "default_enabled": false,
		"config": map[string]any{"failure_action": "allow"},
	})
	svc, _ = app.FindRecordById("services", svc.Id)
	if slices.Contains(svc.GetStringSlice("edge_configs"), off.Id) {
		t.Fatal("a config created off was attached")
	}
	again := mustCreate(t, app, "services", map[string]any{
		"namespace": svc.GetString("namespace"), "name": "again", "type": "web",
		"repo_url": "https://git.example.com/again.git", "runtime": svc.GetString("runtime"),
		"entrypoint": "./again", "tier": svc.GetString("tier"),
	})
	if !slices.Contains(again.GetStringSlice("edge_configs"), waf.Id) || slices.Contains(again.GetStringSlice("edge_configs"), off.Id) {
		t.Fatalf("new service configs = %v", again.GetStringSlice("edge_configs"))
	}
	waf.Set("default_enabled", false)
	if err := app.Save(waf); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if !slices.Contains(svc.GetStringSlice("edge_configs"), waf.Id) {
		t.Fatal("turning default_enabled off removed the config")
	}
	off.Set("default_enabled", true)
	if err := app.Save(off); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if slices.Contains(svc.GetStringSlice("edge_configs"), off.Id) {
		t.Fatal("turning default_enabled on attached the config")
	}
	later := mustCreate(t, app, "services", map[string]any{
		"namespace": svc.GetString("namespace"), "name": "later", "type": "web",
		"repo_url": "https://git.example.com/later.git", "runtime": svc.GetString("runtime"),
		"entrypoint": "./later", "tier": svc.GetString("tier"),
	})
	ids := later.GetStringSlice("edge_configs")
	if slices.Contains(ids, waf.Id) || !slices.Contains(ids, off.Id) {
		t.Fatalf("service created after the flag change = %v", ids)
	}
}

func TestRequiredEnvs(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	rt.Set("required_envs", map[string]any{
		"POSTGRES_PASSWORD": map[string]any{"secret": true, "description": "Used on first start"},
		"POSTGRES_USER":     map[string]any{"description": "Database role"},
	})
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	if msg := unmetRequiredEnv(app, svc); msg != "This runtime requires POSTGRES_PASSWORD and POSTGRES_USER." {
		t.Fatalf("missing = %q", msg)
	}

	storeEnv(t, app, svc, "POSTGRES_PASSWORD", "visible", false)
	user := "postgres"
	if msg := unmetRequiredInputs(app, svc, []envVarInput{
		{Key: "POSTGRES_PASSWORD", Value: &user, Secret: false},
		{Key: "POSTGRES_USER", Value: &user, Secret: false},
	}); msg != "POSTGRES_PASSWORD must be stored as a secret." {
		t.Fatalf("plain = %q", msg)
	}

	blank := "  "
	if msg := unmetRequiredInputs(app, svc, []envVarInput{
		{Key: "POSTGRES_PASSWORD", Value: &blank, Secret: true},
		{Key: "POSTGRES_USER", Value: &user, Secret: false},
	}); msg != "This runtime requires POSTGRES_PASSWORD." {
		t.Fatalf("blank = %q", msg)
	}

	pw, err := app.FindFirstRecordByFilter("env_vars", "key = 'POSTGRES_PASSWORD'")
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Delete(pw); err != nil {
		t.Fatal(err)
	}
	storeEnv(t, app, svc, "POSTGRES_PASSWORD", "s3cret", true)
	storeEnv(t, app, svc, "POSTGRES_USER", "postgres", false)
	if msg := unmetRequiredEnv(app, svc); msg != "" {
		t.Fatalf("satisfied = %q", msg)
	}
	// An empty value keeps the stored secret.
	if msg := unmetRequiredInputs(app, svc, []envVarInput{
		{Key: "POSTGRES_PASSWORD", Secret: true},
		{Key: "POSTGRES_USER", Value: &user, Secret: false},
	}); msg != "" {
		t.Fatalf("kept secret = %q", msg)
	}
}

func TestRetireUnusedRuntimeVersions(t *testing.T) {
	app := newApp(t)
	svc, rel, runner := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	inUse, err := app.FindRecordById("runtime_versions", rel.GetString("runtime_version"))
	if err != nil {
		t.Fatal(err)
	}
	inUse.Set("status", "ready")
	if err := app.Save(inUse); err != nil {
		t.Fatal(err)
	}
	rt, pool := inUse.GetString("runtime"), inUse.GetString("pool")
	mk := func(version int, status string) *core.Record {
		t.Helper()
		return mustCreate(t, app, "runtime_versions", map[string]any{
			"runtime": rt, "pool": pool, "version": version, "status": status, "definition_hash": "h",
			"snapshot": fmt.Sprintf("templates/%s/v%d@ready", rt, version), "built_by": runner.Id,
		})
	}
	inflight := mk(2, "ready")
	mustCreate(t, app, "releases", map[string]any{
		"service": svc.Id, "namespace": svc.GetString("namespace"), "version": 2,
		"status": "building", "runtime_version": inflight.Id, "runner": runner.Id,
	})
	unused := mk(3, "ready")
	failed := mk(4, "failed")
	newest := mk(5, "ready")
	queued := mk(6, "queued")
	// The newest finished build failed: its log stays until a newer build finishes.
	lastFailed := mk(7, "failed")

	if n := retireUnusedRuntimeVersions(app); n != 2 {
		t.Fatalf("retired %d versions, want the unused ready one and the failed one", n)
	}
	status := func(v *core.Record) string {
		t.Helper()
		r, err := app.FindRecordById("runtime_versions", v.Id)
		if err != nil {
			t.Fatal(err)
		}
		return r.GetString("status")
	}
	if status(inUse) != "ready" || status(inflight) != "ready" || status(newest) != "ready" || status(queued) != "queued" || status(lastFailed) != "failed" {
		t.Fatal("retired a version that is in use, in flight, the newest ready or failed, or still building")
	}
	if status(unused) != "retired" || status(failed) != "retired" {
		t.Fatal("left an unused version in place")
	}

	// A newer finished build retires the failed one.
	mk(8, "ready")
	retireUnusedRuntimeVersions(app)
	if status(lastFailed) != "retired" {
		t.Fatal("kept a failed version a newer build replaced")
	}

	// Its builder is dead: nobody will report the retired templates destroyed.
	runner, _ = app.FindRecordById("runners", runner.Id)
	runner.Set("status", "dead")
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	if left, _ := app.FindAllRecords("runtime_versions", dbx.HashExp{"status": "retired"}); len(left) != 0 {
		t.Fatalf("%d retired versions left after their runner died", len(left))
	}
}

func TestDropOrphanedRuntimeVersions(t *testing.T) {
	app := newApp(t)
	_, rel, runner := deployFixture(t, app, 1)
	rv, err := app.FindRecordById("runtime_versions", rel.GetString("runtime_version"))
	if err != nil {
		t.Fatal(err)
	}
	mk := func(version int, builtBy string) *core.Record {
		t.Helper()
		return mustCreate(t, app, "runtime_versions", map[string]any{
			"runtime": rv.GetString("runtime"), "pool": rv.GetString("pool"), "version": version, "status": "retired",
			"definition_hash": "h", "snapshot": fmt.Sprintf("templates/x/v%d@ready", version), "built_by": builtBy,
		})
	}
	mine := mk(10, runner.Id)
	orphan := mk(11, "")
	dropOrphanedRuntimeVersions(app)
	if _, err := app.FindRecordById("runtime_versions", mine.Id); err != nil {
		t.Fatal("dropped a version whose runner will still report it destroyed")
	}
	if _, err := app.FindRecordById("runtime_versions", orphan.Id); err == nil {
		t.Fatal("kept a version nobody will report destroyed")
	}
}

func TestRuntimeMinimum(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	hash := rt.GetString("definition_hash")
	rt.Set("min_cpu", 0.5)
	rt.Set("min_memory_mb", 512)
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	if rt.GetString("definition_hash") != hash {
		t.Fatal("a minimum changed the runtime definition")
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if err := app.Save(svc); err == nil || !strings.Contains(err.Error(), "0.5 CPU and 512 MB") {
		t.Fatalf("small tier accepted: %v", err)
	}
	current, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	big := mustCreate(t, app, "tiers", map[string]any{"name": "ax2", "pool": tierPool(app, current), "cpu": 1, "memory_mb": 1024, "enabled": true, "public": true})
	svc.Set("tier", big.Id)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
}

func TestDailyRuntimeRetirement(t *testing.T) {
	app := newApp(t)
	var job interface{ Run() }
	for _, j := range app.Cron().Jobs() {
		if j.Id() != "retireRuntimeVersions" {
			continue
		}
		if j.Expression() != "0 0 * * *" {
			t.Fatalf("retire schedule = %s, want daily at 00:00 UTC", j.Expression())
		}
		job = j
	}
	if job == nil {
		t.Fatal("retireRuntimeVersions cron was not registered")
	}
	for _, j := range app.Cron().Jobs() {
		if j.Id() == "rebuildRuntimes" {
			t.Fatal("weekly rebuild is still registered")
		}
	}

	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	rt := mustCreate(t, app, "runtimes", map[string]any{
		"name": "none", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true,
	})
	versions := func() []*core.Record {
		t.Helper()
		vs, err := app.FindAllRecords("runtime_versions", dbx.HashExp{"runtime": rt.Id})
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	if len(versions()) != 1 {
		t.Fatalf("create queued %d versions, want 1", len(versions()))
	}
	runner := mustCreate(t, app, "runners", map[string]any{"name": "vm1", "pool": pool.Id, "status": "ready", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
	ready := versions()[0]
	ready.Set("status", "ready")
	ready.Set("built_by", runner.Id)
	if err := app.Save(ready); err != nil {
		t.Fatal(err)
	}
	newest := mustCreate(t, app, "runtime_versions", map[string]any{
		"runtime": rt.Id, "pool": pool.Id, "version": 2, "status": "ready", "definition_hash": "old",
		"snapshot": "templates/" + rt.Id + "/v2@ready", "built_by": runner.Id,
	})

	job.Run()
	if len(versions()) != 2 {
		t.Fatal("the daily retire queued a build")
	}
	if kept, _ := app.FindRecordById("runtime_versions", newest.Id); kept.GetString("status") != "ready" {
		t.Fatal("retired the newest ready version")
	}
	if older, _ := app.FindRecordById("runtime_versions", ready.Id); older.GetString("status") != "retired" {
		t.Fatalf("older version status = %s", older.GetString("status"))
	}
}

func TestEnvVars(t *testing.T) {
	for _, k := range []string{"PORT", "ANGEL_CELL_ID", "1BAD", "has-dash"} {
		if checkEnvKey(k) == "" {
			t.Errorf("%q should be refused", k)
		}
	}
	if msg := checkEnvKey("DATABASE_URL"); msg != "" {
		t.Errorf("DATABASE_URL refused: %s", msg)
	}

	headers := map[string]string{}
	var svcID string
	scenario := tests.ApiScenario{
		Name:   "setting variables makes an env release and hides secrets",
		Method: http.MethodPut,
		Body:   strings.NewReader(`{"vars": [{"key": "GREETING", "value": "hi"}, {"key": "API_TOKEN", "value": "s3cret", "secret": true}]}`),
		TestAppFactory: func(t testing.TB) *tests.TestApp {
			app := newApp(t)
			svc, rel, _ := deployFixture(t.(*testing.T), app, 1)
			if err := setRelease(app, svc.Id, rel); err != nil {
				t.Fatal(err)
			}
			svcID = svc.Id
			headers["Authorization"] = userToken(t, app, "erin")
			return app
		},
		Headers:         headers,
		ExpectedStatus:  200,
		ExpectedContent: []string{`"changed":true`, `"kind":"env_change"`},
		AfterTestFunc: func(t testing.TB, app *tests.TestApp, res *http.Response) {
			svc, _ := app.FindRecordById("services", svcID)
			rel, _ := app.FindRecordById("releases", svc.GetString("release"))
			if rel.GetString("reason") != "env" || rel.GetString("commit_sha") != "abc123" || rel.GetInt("env_version") != 1 {
				t.Errorf("env release = reason %q commit %q env_version %d", rel.GetString("reason"), rel.GetString("commit_sha"), rel.GetInt("env_version"))
			}
			current, _ := app.FindRecordById("releases", rel.GetString("tree"))
			if rel.GetString("dataset") != "none" || rel.GetString("tree") == "" || rel.GetString("tree") == rel.Id || current.GetString("commit_sha") != "abc123" {
				t.Errorf("env release should mount the running checkout, dataset %q tree %q", rel.GetString("dataset"), rel.GetString("tree"))
			}
			secret, _ := app.FindFirstRecordByFilter("env_vars", "key = 'API_TOKEN'")
			if strings.Contains(secret.GetString("ciphertext"), "s3cret") || storedEnv(t, app, svcID, "API_TOKEN") != "s3cret" {
				t.Error("a secret's value must be stored encrypted")
			}
			if b, _ := json.Marshal(secret); strings.Contains(string(b), "s3cret") {
				t.Error("a secret's value is exposed in the record JSON")
			}
			c, _ := app.FindFirstRecordByFilter("cells", "release = {:r}", dbx.Params{"r": rel.Id})
			if c == nil {
				t.Fatal("no cell for the env release")
			}
			runner, _ := app.FindFirstRecordByData("runners", "name", "vm1")
			snap, _ := snapshot(app, runner.Id)
			for _, sc := range snap.Cells {
				if sc.ReleaseID != rel.Id {
					continue
				}
				if sc.Env["GREETING"] != "hi" || sc.Env["API_TOKEN"] != "s3cret" || sc.Env["LANG"] != "C.UTF-8" {
					t.Errorf("cell env = %v; user vars must override the runtime's", sc.Env)
				}
				if sc.Env["ANGEL_CPU"] == "" || sc.Env["ANGEL_MEMORY"] == "" || sc.Env["ANGEL_TIER"] == "" {
					t.Errorf("cell env is missing its placed resources: %v", sc.Env)
				}
			}
		},
	}
	// The URL needs the service's ID, which only exists once the app does.
	app := scenario.TestAppFactory(t)
	scenario.URL = "/api/services/" + svcID + "/env"
	scenario.TestAppFactory = func(testing.TB) *tests.TestApp { return app }
	scenario.Test(t)
}

func TestImmutableEnvVar(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	rt.Set("required_envs", map[string]any{"POSTGRES_PASSWORD": map[string]any{"secret": true, "immutable": true, "description": "Used on first start"}})
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{"Authorization": userToken(t, app, "erin")}
	put := func(body string) *tests.ApiScenario {
		return &tests.ApiScenario{
			Method:                http.MethodPut,
			URL:                   "/api/services/" + svc.Id + "/env",
			Body:                  strings.NewReader(body),
			Headers:               headers,
			DisableTestAppCleanup: true,
			TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
		}
	}
	first := put(`{"vars": [{"key": "POSTGRES_PASSWORD", "value": "s3cret", "secret": true}]}`)
	first.ExpectedStatus = 200
	first.ExpectedContent = []string{`"changed":true`}
	first.Test(t)
	row, err := app.FindFirstRecordByFilter("env_vars", "key = 'POSTGRES_PASSWORD'")
	if err != nil || !row.GetBool("immutable") || storedEnv(t, app, row.GetString("service"), "POSTGRES_PASSWORD") != "s3cret" {
		t.Fatalf("stored password immutable=%v err=%v", row != nil && row.GetBool("immutable"), err)
	}
	changed := put(`{"vars": [{"key": "POSTGRES_PASSWORD", "value": "new", "secret": true}]}`)
	changed.ExpectedStatus = 400
	changed.ExpectedContent = []string{"can't be changed after the service is created"}
	changed.Test(t)
	kept := put(`{"vars": [{"key": "POSTGRES_PASSWORD", "value": null, "secret": true}, {"key": "LOG_LEVEL", "value": "info"}]}`)
	kept.ExpectedStatus = 200
	kept.ExpectedContent = []string{`"changed":true`}
	kept.Test(t)
	if got := storedEnv(t, app, row.GetString("service"), "POSTGRES_PASSWORD"); got != "s3cret" {
		t.Fatalf("password changed to %q", got)
	}
	omitted := put(`{"vars": [{"key": "LOG_LEVEL", "value": "info"}]}`)
	omitted.ExpectedStatus = 400
	omitted.ExpectedContent = []string{"This runtime requires POSTGRES_PASSWORD"}
	omitted.Test(t)
	rt.Set("required_envs", nil)
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	// The stored flag stays, so the value still cannot be edited.
	still := put(`{"vars": [{"key": "POSTGRES_PASSWORD", "value": "new", "secret": true}, {"key": "LOG_LEVEL", "value": "info"}]}`)
	still.ExpectedStatus = 400
	still.ExpectedContent = []string{"can't be changed after the service is created"}
	still.Test(t)
	// It can be removed once the runtime no longer requires it.
	removed := put(`{"vars": [{"key": "LOG_LEVEL", "value": "info"}]}`)
	removed.ExpectedStatus = 200
	removed.ExpectedContent = []string{`"changed":true`}
	removed.Test(t)
	if _, err := app.FindFirstRecordByFilter("env_vars", "key = 'POSTGRES_PASSWORD'"); err == nil {
		t.Fatal("immutable variable was not deleted")
	}
}

func TestRepoURLs(t *testing.T) {
	for url, ok := range map[string]bool{
		"https://github.com/acme/app.git":             true,
		"https://user:token@git.example.com/acme/app": false,
		"http://github.com/acme/app.git":              false,
		"git://github.com/acme/app.git":               false,
		"ssh://git@github.com/acme/app.git":           true,
		"ssh://git@git.example.com:2222/acme/app.git": true,
		"ssh://git:pw@github.com/acme/app.git":        false,
		"git@github.com:acme/app.git":                 true,
		"github.com:acme/app.git":                     true,
		"git@github.com:/acme/app.git":                false,
		"git@github.com:":                             false,
		"git@github.com:acme/app.git?x=1":             false,
		"https://github.com":                          false,
		"https://github.com/acme/app.git?ref=x":       false,
		"file:///etc":                                 false,
	} {
		if validRepoURL(url) != ok {
			t.Errorf("validRepoURL(%q) = %v, want %v", url, !ok, ok)
		}
	}
}

func TestEditorSourceDeploy(t *testing.T) {
	app := newApp(t)
	svc, current, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	runtimeVersion, err := app.FindRecordById("runtime_versions", current.GetString("runtime_version"))
	if err != nil {
		t.Fatal(err)
	}
	runtimeVersion.Set("status", "ready")
	if err := app.Save(runtimeVersion); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("repo_url", "")
	svc.Set("source_filename", "server.js")
	svc.Set("source_code", "console.log('hello')\n")
	if err := app.Save(svc); err != nil {
		t.Fatalf("saving editor service: %v", err)
	}

	(&tests.ApiScenario{
		Name:                  "deploy editor source",
		Method:                http.MethodPost,
		URL:                   "/api/services/" + svc.Id + "/deploy",
		Body:                  strings.NewReader(`{}`),
		Headers:               map[string]string{"Authorization": userToken(t, app, "erin")},
		TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
		ExpectedStatus:        200,
		ExpectedContent:       []string{`"status":"checking_out"`, `Preparing server.js`},
		DisableTestAppCleanup: true,
	}).Test(t)

	releases, err := app.FindRecordsByFilter("releases", "service = {:service}", "-version", 1, 0, dbx.Params{"service": svc.Id})
	if err != nil || len(releases) != 1 {
		t.Fatalf("release: %v, %v", releases, err)
	}
	rel := releases[0]
	if rel.GetString("source_filename") != "server.js" || plainField(t, app, "releases", rel.Id, "source_code") != "console.log('hello')\n" || rel.GetString("ref") != "server.js" {
		t.Fatalf("editor source was not snapshotted: %v", rel.FieldsData())
	}
	svc.Set("release", rel.Id)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	(&tests.ApiScenario{
		Name:                  "read deployed editor source",
		Method:                http.MethodGet,
		URL:                   "/api/services/" + svc.Id + "/deployed-source",
		Headers:               map[string]string{"Authorization": userToken(t, app, "erin")},
		TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
		ExpectedStatus:        200,
		ExpectedContent:       []string{`"version":2`, `"source_filename":"server.js"`, `"source_code":"console.log('hello')\n"`},
		DisableTestAppCleanup: true,
	}).Test(t)
	newUser(t, app, "mallory")
	(&tests.ApiScenario{
		Name:                  "deployed source stays private to namespace readers",
		Method:                http.MethodGet,
		URL:                   "/api/services/" + svc.Id + "/deployed-source",
		Headers:               map[string]string{"Authorization": userToken(t, app, "mallory")},
		TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
		ExpectedStatus:        404,
		ExpectedContent:       []string{"Service not found."},
		DisableTestAppCleanup: true,
	}).Test(t)
	snap, err := snapshot(app, runner.Id)
	if err != nil || len(snap.Releases) != 1 {
		t.Fatalf("snapshot: %+v, %v", snap, err)
	}
	if got := snap.Releases[0]; got.SourceFilename != "server.js" || got.SourceCode != "console.log('hello')\n" || got.RepoURL != "" {
		t.Fatalf("runner release = %+v", got)
	}

	svc.Set("source_filename", "../server.js")
	if err := app.Save(svc); err == nil {
		t.Fatal("accepted a source filename with a path")
	}
}

func TestModels(t *testing.T) {
	headers := map[string]string{}
	var std *core.Record
	factory := func(t testing.TB) *tests.TestApp {
		app := newApp(t)
		newUser(t, app, "erin")
		std = mustCreate(t, app, "runner_pools", map[string]any{"name": "x86-64", "cpu_overcommit": 4, "memory_overcommit": 1})
		arm := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
		empty := mustCreate(t, app, "runner_pools", map[string]any{"name": "empty", "cpu_overcommit": 1, "memory_overcommit": 1})
		// Two groups share the x86-64 pool: general-purpose and storage-dedicated tiers.
		general := mustCreate(t, app, "tier_groups", map[string]any{"name": "general", "display_name": "Standard", "description": "General purpose", "pool": std.Id, "sort_order": 1})
		storage := mustCreate(t, app, "tier_groups", map[string]any{"name": "storage", "display_name": "Storage", "description": "Fast disks", "pool": std.Id, "sort_order": 2})
		armGroup := mustCreate(t, app, "tier_groups", map[string]any{"name": "arm", "pool": arm.Id, "sort_order": 3})
		hidden := mustCreate(t, app, "tier_groups", map[string]any{"name": "hidden-group", "pool": empty.Id})
		mustCreate(t, app, "tiers", map[string]any{"name": "x2", "group": general.Id, "cpu": 0.5, "memory_mb": 512, "enabled": true, "public": true, "sort_order": 2})
		mustCreate(t, app, "tiers", map[string]any{"name": "x1", "group": general.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true, "sort_order": 1})
		mustCreate(t, app, "tiers", map[string]any{"name": "s1", "group": storage.Id, "cpu": 0.25, "memory_mb": 256, "disk_write_mbps": 200, "enabled": true, "public": true})
		mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "group": armGroup.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true})
		mustCreate(t, app, "tiers", map[string]any{"name": "hidden", "group": hidden.Id, "cpu": 1, "memory_mb": 1024, "enabled": true, "public": false})
		mustCreate(t, app, "runtimes", map[string]any{"name": "none", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{std.Id, arm.Id, empty.Id}, "enabled": true, "sort_order": 2})
		icon, err := filesystem.NewFileFromBytes([]byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`), "node.svg")
		if err != nil {
			t.Fatal(err)
		}
		mustCreate(t, app, "runtimes", map[string]any{"name": "node24", "display_name": "Node.js", "description": "Node.js 24 with npm", "example_entrypoint": "node server.js",
			"example_source_filename": "server.js", "example_source_code": "console.log('hello')\n",
			"example_build_script": "npm install\nnpm run build", "example_build_script_prefill": true, "example_entrypoint_editor": "node server.js",
			"required_envs": map[string]any{"POSTGRES_PASSWORD": map[string]any{"secret": true, "description": "Superuser password"}, "POSTGRES_USER": map[string]any{"default": "postgres", "description": "Database role"}},
			"icon":          icon, "base_packages": []string{"FreeBSD-set-minimal-jail"}, "packages": []string{"node24"}, "pools": []string{std.Id}, "enabled": true, "sort_order": 1})
		// Bun needs 512 MB: only x2 qualifies in Standard, and nothing in Storage.
		mustCreate(t, app, "runtimes", map[string]any{"name": "bun", "display_name": "Bun", "example_source_filename": "index.ts", "example_source_code": "Bun.serve({})\n", "min_memory_mb": 512, "default_port": 3000,
			"base_packages": []string{"FreeBSD-set-minimal-jail"}, "packages": []string{"bun"}, "pools": []string{std.Id}, "enabled": true, "sort_order": 3})
		headers["Authorization"] = userToken(t, app, "erin")
		return app
	}
	scenarios := []tests.ApiScenario{
		{
			Name:           "models are tier groups with their tiers and runtimes, without pool internals",
			Method:         http.MethodGet,
			URL:            "/api/platform/models",
			TestAppFactory: factory,
			Headers:        headers,
			ExpectedStatus: 200,
			ExpectedContent: []string{`"name":"Standard"`, `"description":"General purpose"`, `"name":"Storage"`, `"name":"s1"`, `"disk_write_mbps":200`, `"name":"arm"`, `"name":"x1"`,
				`"name":"Node.js"`, `"description":"Node.js 24 with npm"`, `"icon":"/api/files/`, `"example_entrypoint":"node server.js"`,
				`"example_source_filename":"server.js"`, `"example_source_code":"console.log('hello')\n"`,
				`"example_build_script":"npm install\nnpm run build"`, `"example_build_script_prefill":true`, `"example_entrypoint_editor":"node server.js"`},
			NotExpectedContent: []string{`"name":"hidden-group"`, `"name":"hidden"`, `overcommit`, `"name":"x86-64"`, `"name":"empty"`},
			AfterTestFunc: func(t testing.TB, app *tests.TestApp, res *http.Response) {
				var models []Model
				if err := json.NewDecoder(res.Body).Decode(&models); err != nil {
					t.Fatal(err)
				}
				var names []string
				for _, m := range models {
					names = append(names, m.Name)
					if (m.Name == "Standard" || m.Name == "Storage") && m.Pool != std.Id {
						t.Errorf("%s is on pool %s, want %s", m.Name, m.Pool, std.Id)
					}
				}
				if !slices.Equal(names, []string{"Standard", "Storage", "arm"}) {
					t.Errorf("models = %v, want the three groups with public tiers, in order", names)
				}
				want := map[string]RequiredEnv{
					"POSTGRES_PASSWORD": {Secret: true, Description: "Superuser password"},
					"POSTGRES_USER":     {Description: "Database role", Default: "postgres"},
				}
				found := false
				for _, model := range models {
					for _, runtime := range model.Runtimes {
						if runtime.Slug != "node24" {
							continue
						}
						found = true
						if !maps.Equal(runtime.RequiredEnvs, want) {
							t.Errorf("required envs for %s: got %+v, want %+v", model.Name, runtime.RequiredEnvs, want)
						}
					}
				}
				if !found {
					t.Error("Node.js runtime missing from models")
				}
				// A runtime can declare a default port; it is not application-only.
				found = false
				for _, model := range models {
					for _, runtime := range model.Runtimes {
						if runtime.Slug != "bun" {
							continue
						}
						found = true
						if runtime.Application || runtime.DefaultPort != 3000 {
							t.Errorf("bun default port = %d, application = %v", runtime.DefaultPort, runtime.Application)
						}
					}
				}
				if !found {
					t.Error("Bun runtime missing from models")
				}
			},
		},
		{
			Name:               "runtimes are listed once each, with the smallest eligible tier per model and no example code",
			Method:             http.MethodGet,
			URL:                "/api/platform/runtimes",
			TestAppFactory:     factory,
			Headers:            headers,
			ExpectedStatus:     200,
			NotExpectedContent: []string{"example_source_code", "console.log", "Bun.serve", `"name":"hidden"`},
			AfterTestFunc: func(t testing.TB, app *tests.TestApp, res *http.Response) {
				var runtimes []RuntimeSummary
				if err := json.NewDecoder(res.Body).Decode(&runtimes); err != nil {
					t.Fatal(err)
				}
				smallest := map[string][]string{}
				for _, r := range runtimes {
					if _, seen := smallest[r.Slug]; seen {
						t.Errorf("%s is listed twice", r.Slug)
					}
					smallest[r.Slug] = []string{}
					for _, m := range r.Models {
						smallest[r.Slug] = append(smallest[r.Slug], m.Name+":"+m.SmallestTier.Name)
					}
				}
				if !slices.Equal(smallest["node24"], []string{"Standard:x1", "Storage:s1"}) || !slices.Equal(smallest["bun"], []string{"Standard:x2"}) ||
					!slices.Equal(smallest["none"], []string{"Standard:x1", "Storage:s1", "arm:ax1"}) {
					t.Errorf("smallest tiers = %v", smallest)
				}
			},
		},
		{
			Name:            "one runtime in full, by slug, with every eligible tier smallest first",
			Method:          http.MethodGet,
			URL:             "/api/platform/runtimes?runtime=node24",
			TestAppFactory:  factory,
			Headers:         headers,
			ExpectedStatus:  200,
			ExpectedContent: []string{`"slug":"node24"`, `"example_source_code":"console.log('hello')\n"`, `"required_envs":`},
			AfterTestFunc: func(t testing.TB, app *tests.TestApp, res *http.Response) {
				var detail RuntimeDetail
				if err := json.NewDecoder(res.Body).Decode(&detail); err != nil {
					t.Fatal(err)
				}
				if len(detail.Models) != 2 || len(detail.Models[0].Tiers) != 2 || detail.Models[0].Tiers[0].Name != "x1" || detail.Models[0].Tiers[1].Name != "x2" {
					t.Errorf("unexpected runtime detail: %+v", detail.Models)
				}
			},
		},
		{
			Name:            "an unknown runtime is not found",
			Method:          http.MethodGet,
			URL:             "/api/platform/runtimes?runtime=cobol",
			TestAppFactory:  factory,
			Headers:         headers,
			ExpectedStatus:  404,
			ExpectedContent: []string{"Runtime not found"},
		},
		{
			Name:            "users can read tier groups",
			Method:          http.MethodGet,
			URL:             "/api/collections/tier_groups/records?sort=sort_order",
			TestAppFactory:  factory,
			Headers:         headers,
			ExpectedStatus:  200,
			ExpectedContent: []string{`"totalItems":4`, `"display_name":"Standard"`},
		},
		{
			Name:            "but not runner pools",
			Method:          http.MethodGet,
			URL:             "/api/collections/runner_pools/records",
			TestAppFactory:  factory,
			Headers:         headers,
			ExpectedStatus:  403,
			ExpectedContent: []string{"Only superusers"},
		},
	}
	for _, s := range scenarios {
		s.Test(t)
	}
}

func TestTierGroups(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	group, _ := app.FindRecordById("tier_groups", tier.GetString("group"))
	if tierPool(app, tier) == "" || tierPool(app, tier) != group.GetString("pool") {
		t.Fatalf("tier pool = %q, want its group's %q", tierPool(app, tier), group.GetString("pool"))
	}
	if _, err := create(t, app, "tiers", map[string]any{"name": "orphan", "cpu": 1, "memory_mb": 512, "enabled": true}); err == nil {
		t.Fatal("a tier without a group was saved")
	}

	// A second group on the same pool: a service with a volume can move to its tiers.
	storage := mustCreate(t, app, "tier_groups", map[string]any{"name": "storage", "pool": group.GetString("pool")})
	big := mustCreate(t, app, "tiers", map[string]any{"name": "s1", "group": storage.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true})
	other := mustCreate(t, app, "runner_pools", map[string]any{"name": "other", "cpu_overcommit": 1, "memory_overcommit": 1})
	elsewhere := mustCreate(t, app, "tiers", map[string]any{"name": "o1", "pool": other.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true})
	runner, _ := app.FindFirstRecordByData("runners", "pool", group.GetString("pool"))
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, app, "volumes", map[string]any{"namespace": svc.GetString("namespace"), "name": "data", "pool": group.GetString("pool"), "size_mb": 512, "service": svc.Id, "mount_path": "data"})
	move := func(tierID string) error {
		s, _ := app.FindRecordById("services", svc.Id)
		s.Set("tier", tierID)
		return app.Save(s)
	}
	if err := move(elsewhere.Id); err == nil {
		t.Fatal("a service with a volume moved to a tier on another pool")
	}
	if err := move(big.Id); err != nil {
		t.Fatalf("moving to a group on the same pool: %v", err)
	}

	// A group with tiers can't move to another pool.
	storage.Set("pool", other.Id)
	if err := app.Save(storage); err == nil {
		t.Fatal("a group with tiers changed pool")
	}
}

func TestNetworkRanges(t *testing.T) {
	for in, ok := range map[string]bool{
		"10.10.0.0/16": true, "172.16.4.0/24": true, "192.168.0.0/28": true, "10.0.0.0/8": true,
		"10.10.0.1/16": false, "100.64.0.0/16": false, "8.8.8.0/24": false, "10.0.0.0/30": false,
		"172.0.0.0/8": false, "fd00::/64": false, "nope": false,
	} {
		if _, msg := parseNetworkRange(in); (msg == "") != ok {
			t.Errorf("parseNetworkRange(%q): %q", in, msg)
		}
	}
	if got := lastAddr(netip.MustParsePrefix("10.10.0.0/16")).String(); got != "10.10.255.255" {
		t.Errorf("lastAddr = %s", got)
	}
}

func TestNetworks(t *testing.T) {
	app := newApp(t)
	svc, rel, runner := deployFixture(t, app, 2)
	ns := svc.GetString("namespace")

	backend := mustCreate(t, app, "networks", map[string]any{"namespace": ns, "name": "backend", "ip_range": "10.10.0.0/16"})
	if _, err := create(t, app, "networks", map[string]any{"namespace": ns, "name": "other", "ip_range": "10.10.4.0/24"}); err == nil {
		t.Error("an overlapping range in the same namespace was accepted")
	}
	// Another namespace may reuse the range.
	u, _ := newUser(t, app, "frank")
	ns2, _ := app.FindFirstRecordByData("namespaces", "personal_for", u.Id)
	theirs := mustCreate(t, app, "networks", map[string]any{"namespace": ns2.Id, "name": "backend", "ip_range": "10.10.0.0/16"})
	if backend.GetInt("vxlan_id") == 0 || backend.GetInt("vxlan_id") == theirs.GetInt("vxlan_id") {
		t.Errorf("VNIs must be assigned and unique: %d, %d", backend.GetInt("vxlan_id"), theirs.GetInt("vxlan_id"))
	}
	backend, _ = app.FindRecordById("networks", backend.Id)
	backend.Set("ip_range", "10.20.0.0/16")
	if err := app.Save(backend); err == nil {
		t.Error("a network's range changed")
	}

	// A service can't join another namespace's network.
	svc.Set("network", theirs.Id)
	if err := app.Save(svc); err == nil {
		t.Error("a service joined another namespace's network")
	}

	// Joining rolls the cells; each new cell gets its own address.
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("network", backend.Id)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "network": backend.Id})
	if len(cells) != 2 || cells[0].GetString("network_address") == cells[1].GetString("network_address") ||
		!strings.HasPrefix(cells[0].GetString("network_address"), "10.10.0.") || cells[0].GetString("network_address") == "10.10.0.1" {
		t.Fatalf("cells in the network: %d, addresses %q %q", len(cells), cells[0].GetString("network_address"), cells[1].GetString("network_address"))
	}

	// Readiness of a networked cell gives runners a new revision (DNS depends on it).
	before := revision(t, app)
	setCellState(t, app, cells[0], "running", "100.96.1.3")
	if revision(t, app) == before {
		t.Error("a networked cell becoming ready didn't bump the revision")
	}
	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	var c api.Cell
	for _, sc := range snap.Cells {
		if sc.ID == cells[0].Id {
			c = sc
		}
	}
	if c.Network == nil || c.Network.Name != "backend" || c.Network.Bits != 16 || c.Network.Address != cells[0].GetString("network_address") ||
		c.Env["ANGEL_PRIVATE_IP"] != c.Network.Address || c.Env["ANGEL_NETWORK"] != "backend" {
		t.Fatalf("snapshot cell network = %+v, env %v", c.Network, c.Env)
	}
	if len(snap.Networks) != 1 || len(snap.Networks[0].Records["hello"]) != 1 || snap.Networks[0].Records["hello"][0] != c.Network.Address {
		t.Fatalf("snapshot DNS = %+v (only the healthy cell should be listed)", snap.Networks)
	}

	// A network with services can't be deleted.
	if err := app.Delete(backend); err == nil {
		t.Error("deleted a network that has services")
	}
}

func slugOf(t testing.TB, app core.App, namespaceID string) string {
	t.Helper()
	ns, err := app.FindRecordById("namespaces", namespaceID)
	if err != nil {
		t.Fatal(err)
	}
	return ns.GetString("slug")
}

// my-app.erin is my-app in erin, not my in a namespace named app.erin.

// A hyphen can sit in either label. The dot keeps the two addresses apart.

// Two characters are still refused. The name pattern stays at least 3.

// "console" can't be taken by a service.

// Recording an edge's status after a push must not wake the edge reconciler, or it pushes
// again at once, forever.

// Memory can be oversold: a runner's allocatable memory is its RAM times memory_overcommit,
// above 1 too.
func TestMemoryOversell(t *testing.T) {
	app := newApp(t)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "oversold", "cpu_overcommit": 4, "memory_overcommit": 2.5})
	mustCreate(t, app, "pool_join_tokens", map[string]any{"pool": pool.Id, "token_hash": HashToken("join-oversold")})
	if _, err := enrollRunner(context.Background(), app, api.RegisterRequest{
		Token: "join-oversold", Name: "big", MachineArch: "amd64", CPUCount: 1, MemoryBytes: 3221225472,
	}); err != nil {
		t.Fatal(err)
	}
	r, err := app.FindFirstRecordByData("runners", "name", "big")
	if err != nil {
		t.Fatal(err)
	}
	if r.GetFloat("allocatable_cpu") != 4 || r.GetInt("allocatable_memory") != 8053063680 {
		t.Errorf("allocatable = %v CPU, %v bytes; want 4 and 7.5 GiB", r.GetFloat("allocatable_cpu"), r.GetInt("allocatable_memory"))
	}
}

// A runtime's display name, description, icon and order are presentation only: editing them
// never queues a new build.
func TestRuntimePresentationDoesNotRebuild(t *testing.T) {
	app := newApp(t)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "p", "cpu_overcommit": 1, "memory_overcommit": 1})
	rt := mustCreate(t, app, "runtimes", map[string]any{"name": "none", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true})
	rt, _ = app.FindRecordById("runtimes", rt.Id)
	rt.Set("display_name", "Static binary")
	rt.Set("description", "Bring a self-contained binary")
	rt.Set("sort_order", 5)
	rt.Set("example_entrypoint", "./start.sh")
	rt.Set("example_source_filename", "main.c")
	rt.Set("example_source_code", "int main(void) { return 0; }\n")
	rt.Set("example_build_script", "cc -o main main.c")
	rt.Set("example_build_script_prefill", true)
	rt.Set("example_entrypoint_editor", "./main")
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	if n, _ := app.CountRecords("runtime_versions", dbx.HashExp{"runtime": rt.Id}); n != 1 {
		t.Errorf("runtime versions = %d, want 1: presentation changes must not queue a build", n)
	}
}

func TestMountPaths(t *testing.T) {
	for in, want := range map[string]string{"uploads": "uploads", "/srv/uploads/": "uploads", "data/db": "data/db", "a//b": "a/b"} {
		if got, msg := cleanMountPath(in); got != want || msg != "" {
			t.Errorf("cleanMountPath(%q) = %q, %q", in, got, msg)
		}
	}
	for _, in := range []string{"", "/", "../etc", "a/../b", ".git", "a b", "x;rm"} {
		if _, msg := cleanMountPath(in); msg == "" {
			t.Errorf("cleanMountPath(%q) was accepted", in)
		}
	}
}

func TestVolumes(t *testing.T) {
	app := newApp(t)
	svc, rel, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	ns := svc.GetString("namespace")
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	old, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	setCellState(t, app, old[0], "running", "100.96.1.3")

	// A new volume is placed on a runner of its model, detached.
	vol := mustCreate(t, app, "volumes", map[string]any{"namespace": ns, "name": "data", "pool": tierPool(app, tier), "size_mb": 1024})
	vol, _ = app.FindRecordById("volumes", vol.Id)
	if vol.GetString("runner") != runner.Id || vol.GetString("desired_state") != "present" || vol.GetString("status") != "pending" {
		t.Fatalf("new volume = %v", vol.FieldsData())
	}

	// Attaching it stops the service's cell first: no new cell while the old one holds the slot.
	vol.Set("service", svc.Id)
	vol.Set("mount_path", "/srv/uploads/")
	if err := app.Save(vol); err != nil {
		t.Fatal(err)
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	if len(cells) != 1 || cells[0].GetString("desired_state") != "stopped" {
		t.Fatalf("attaching should stop the old cell before starting a new one: %d cells", len(cells))
	}
	// Once the runner reports it gone, the new cell starts with the volume.
	if err := app.Delete(cells[0]); err != nil {
		t.Fatal(err)
	}
	if err := reconcileCells(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	cells, _ = app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	if len(cells) != 1 || len(cellMounts(cells[0])) != 1 || cellMounts(cells[0])[0].Path != "uploads" {
		t.Fatalf("new cell mounts = %s", cells[0].GetString("mounts"))
	}

	// The runner gets the volume, the cell's mount and the checkout's kept path.
	mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": ns, "version": 2, "status": "queued", "runner": runner.Id, "ref": "main"})
	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Volumes) != 1 || snap.Volumes[0].SizeMB != 1024 || snap.Volumes[0].DesiredState != "present" {
		t.Errorf("snapshot volumes = %+v", snap.Volumes)
	}
	var cellVols []api.CellVolume
	for _, c := range snap.Cells {
		if c.ID == cells[0].Id {
			cellVols = c.Volumes
		}
	}
	if len(cellVols) != 1 || cellVols[0].Path != "uploads" || cellVols[0].NamespaceID != ns {
		t.Errorf("cell volumes = %+v", cellVols)
	}
	if len(snap.Releases) != 1 || !slices.Equal(snap.Releases[0].KeepPaths, []string{"uploads"}) {
		t.Errorf("release keep paths = %+v", snap.Releases)
	}

	// A volume-backed service can stop at zero cells, but can't scale past one.
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("cell_count", 2)
	if err := app.Save(svc); err == nil {
		t.Error("a service with a volume scaled to two cells")
	}
	svc.Set("cell_count", 0)
	if err := app.Save(svc); err != nil {
		t.Fatalf("scaling a service with a volume to zero: %v", err)
	}
	cells, _ = app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	if len(cells) != 1 || cells[0].GetString("desired_state") != "stopped" {
		t.Fatalf("scaling to zero should stop the volume-backed cell: %+v", cells)
	}
	vol, _ = app.FindRecordById("volumes", vol.Id)
	if vol.GetString("service") != svc.Id || vol.GetString("desired_state") != "present" {
		t.Fatalf("scaling to zero changed the attached volume: %v", vol.FieldsData())
	}

	// Mounts can't overlap and volumes can't shrink.
	if _, err := create(t, app, "volumes", map[string]any{"namespace": ns, "name": "nested", "pool": tierPool(app, tier), "size_mb": 64, "service": svc.Id, "mount_path": "uploads/thumbs"}); err == nil {
		t.Error("a volume nested in another was attached")
	}
	vol.Set("size_mb", 512)
	if err := app.Save(vol); err == nil {
		t.Error("a volume shrank")
	}

	// Deleting: refused while attached; once detached, it's marked deleted and waits for its runner.
	token := userToken(t, app, "erin")
	del := func(name string, status int, content string) {
		(&tests.ApiScenario{
			Name:                  name,
			Method:                http.MethodDelete,
			URL:                   "/api/collections/volumes/records/" + vol.Id,
			Headers:               map[string]string{"Authorization": token},
			TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
			ExpectedStatus:        status,
			ExpectedContent:       []string{content},
			DisableTestAppCleanup: true,
		}).Test(t)
	}
	del("delete an attached volume", 400, "Detach this volume")
	vol, _ = app.FindRecordById("volumes", vol.Id)
	vol.Set("service", "")
	if err := app.Save(vol); err != nil {
		t.Fatal(err)
	}
	(&tests.ApiScenario{
		Name:                  "delete a detached volume",
		Method:                http.MethodDelete,
		URL:                   "/api/collections/volumes/records/" + vol.Id,
		Headers:               map[string]string{"Authorization": token},
		TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
		ExpectedStatus:        204,
		DisableTestAppCleanup: true,
	}).Test(t)
	vol, err = app.FindRecordById("volumes", vol.Id)
	if err != nil || vol.GetString("desired_state") != "deleted" {
		t.Fatalf("a deleted volume should stay until its runner destroys it: %v", err)
	}
}

func TestBuilds(t *testing.T) {
	app := newApp(t)
	svc, rel, runner := deployFixture(t, app, 1)
	ns := svc.GetString("namespace")
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("build_script", "npm ci\nnpm run build")
	svc.Set("root_dir", "web")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	build := mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": ns, "version": 2, "status": "queued", "runner": runner.Id,
		"ref": "main", "runtime_version": rel.GetString("runtime_version"), "port": 3000, "build_script": svc.GetString("build_script")})
	dep := mustCreate(t, app, "deployments", map[string]any{"service": svc.Id, "namespace": ns, "release": build.Id, "kind": "deploy", "status": "checking_out"})

	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Releases) != 1 {
		t.Fatalf("releases = %d", len(snap.Releases))
	}
	r := snap.Releases[0]
	nsRec, _ := app.FindRecordById("namespaces", ns)
	if r.BuildScript != "npm ci\nnpm run build" || r.RootDir != "web" || r.RuntimeVersion == "" || r.BuildEnv["PORT"] != "3000" || r.BuildEnv["GREETING"] != "from the runtime" ||
		!strings.Contains(string(r.BuildResources), `"memory_mb":256`) || r.LogAccountID != nsRec.GetInt("logs_account_id") || r.NamespaceID != ns || r.ServiceName != "hello" {
		t.Errorf("release build = %+v", r)
	}

	// The runner reports the build. The output is not stored on the release.
	if err = applyReleaseStatus(context.Background(), app, build, api.ReleaseStatus{Status: "building", CommitSHA: "abc1234def"}); err != nil {
		t.Fatal(err)
	}
	if err = applyReleaseStatus(context.Background(), app, build, api.ReleaseStatus{Status: "failed", Error: "The build failed (exit status 1)."}); err != nil {
		t.Fatal(err)
	}
	build, _ = app.FindRecordById("releases", build.Id)
	if build.GetString("status") != "failed" || build.GetString("error") != "The build failed (exit status 1)." {
		t.Errorf("release = %v", build.FieldsData())
	}
	dep, _ = app.FindRecordById("deployments", dep.Id)
	if events := dep.GetString("events"); !strings.Contains(events, "building") || !strings.Contains(events, "The build failed") {
		t.Errorf("deployment events = %s", events)
	}
}

func TestTierRuntimeEnvs(t *testing.T) {
	app := newApp(t)
	svc, rel, runner := deployFixture(t, app, 1)
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	tier.Set("envs", map[string]any{
		"none": map[string]string{"GOMEMLIMIT": "128MiB", "GOGC": "20"},
		"bun":  map[string]string{"BUN_ONLY": "1"},
	})
	tier.Set("build_envs", map[string]any{
		"none": map[string]string{"GOFLAGS": "-p=1"},
		"bun":  map[string]string{"BUN_BUILD": "1"},
	})
	if err := app.Save(tier); err != nil {
		t.Fatal(err)
	}
	storeEnv(t, app, svc, "GOMEMLIMIT", "64MiB", false)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	if len(cells) != 1 {
		t.Fatalf("cells = %d", len(cells))
	}
	setCellState(t, app, cells[0], "running", "100.96.1.3")

	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Cells) != 1 {
		t.Fatalf("snapshot cells = %d", len(snap.Cells))
	}
	env := snap.Cells[0].Env
	if env["GOMEMLIMIT"] != "64MiB" || env["GOGC"] != "20" || env["GREETING"] != "from the runtime" {
		t.Fatalf("cell env = %v", env)
	}
	if _, ok := env["GOFLAGS"]; ok {
		t.Fatal("a build variable reached the running service")
	}
	if _, ok := env["BUN_ONLY"]; ok {
		t.Fatal("bun variables reached the go runtime")
	}

	ns := svc.GetString("namespace")
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("build_script", "go build")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": ns, "version": 2, "status": "queued", "runner": runner.Id,
		"ref": "main", "runtime_version": rel.GetString("runtime_version"), "port": 3000, "build_script": "go build"})
	snap, err = snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	var buildEnv map[string]string
	for _, r := range snap.Releases {
		if r.BuildScript != "" {
			buildEnv = r.BuildEnv
		}
	}
	if buildEnv["GOFLAGS"] != "-p=1" || buildEnv["GOMEMLIMIT"] != "64MiB" || buildEnv["GREETING"] != "from the runtime" {
		t.Fatalf("build env = %v", buildEnv)
	}
	if _, ok := buildEnv["GOGC"]; ok {
		t.Fatal("a run variable from the tier reached the build")
	}
	if _, ok := buildEnv["BUN_BUILD"]; ok {
		t.Fatal("bun build variables reached the go runtime")
	}

	tier, _ = app.FindRecordById("tiers", tier.Id)
	tier.Set("envs", map[string]any{"none": map[string]string{"PORT": "1"}})
	if err := app.Save(tier); err == nil {
		t.Fatal("accepted a platform variable")
	}
	tier, _ = app.FindRecordById("tiers", tier.Id)
	tier.Set("build_envs", map[string]any{"Go": map[string]string{"GOFLAGS": "-p=1"}})
	if err := app.Save(tier); err == nil {
		t.Fatal("accepted a runtime name that is not a label")
	}
}

// The application's command wins, there's no repository, and the port is private.

// A required mount path is part of the application, not the template, and a volume has to use it.

// Other services still need a repository, and can't be private.

// Deploying it starts the cells straight away: nothing to check out.

// A private service never gets a public route.
