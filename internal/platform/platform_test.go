package platform

import (
	"context"
	"encoding/json"
	"errors"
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
	app, err := tests.NewTestApp(t.TempDir())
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
	app, err := tests.NewTestApp(t.TempDir())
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

	used, err := tests.NewTestApp(t.TempDir())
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

	wrong, err := tests.NewTestApp(t.TempDir())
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

func TestCellsRollWithoutDowntime(t *testing.T) {
	app := newApp(t)
	svc, rel, runner := deployFixture(t, app, 2)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	if len(cells) != 2 {
		t.Fatalf("want 2 cells, got %d", len(cells))
	}
	for i, c := range cells {
		if c.GetString("release") != rel.Id || c.GetString("runner") != runner.Id || c.GetString("desired_state") != "running" {
			t.Errorf("cell %d not placed: %+v", i, c.FieldsData())
		}
		setCellState(t, app, c, "running", fmt.Sprintf("100.96.1.%d", 3+2*i))
	}

	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Cells) != 2 || snap.Cells[0].Env["PORT"] != "3000" || snap.Cells[0].Env["GREETING"] != "from the runtime" ||
		snap.Cells[0].Env["ANGEL_SERVICE_ID"] != svc.Id || snap.Cells[0].Env["ANGEL_CELL_ID"] == "" {
		t.Fatalf("snapshot cells = %+v", snap.Cells)
	}

	// A new release: every slot gets a new cell, and the old cell stays until its replacement is healthy.
	ns := svc.GetString("namespace")
	rel2 := mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": ns, "version": 2, "status": "ready", "runner": runner.Id, "commit_sha": "def456", "port": 3000})
	svc, _ = app.FindRecordById("services", svc.Id)
	if err := setRelease(app, svc.Id, rel2); err != nil {
		t.Fatal(err)
	}
	running, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "desired_state": "running"})
	if len(running) != 4 {
		t.Fatalf("during the rollout want 2 old + 2 new running cells, got %d", len(running))
	}
	newCells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "release": rel2.Id})
	setCellState(t, app, newCells[0], "running", "100.96.1.7")
	if err := reconcileCells(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	old, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "release": rel.Id, "desired_state": "stopped"})
	if len(old) != 1 || old[0].GetInt("slot") != newCells[0].GetInt("slot") {
		t.Fatalf("only the old cell of the healthy slot should stop; stopped: %d", len(old))
	}

	// Scaling down stops the cells above the count.
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("cell_count", 1)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	if n, _ := app.CountRecords("cells", dbx.HashExp{"service": svc.Id, "desired_state": "running", "slot": 1}); n != 0 {
		t.Error("slot 1 should be stopping after scaling to 1 cell")
	}

	// Status reports from runners don't give runners a new revision.
	before := revision(t, app)
	setCellState(t, app, newCells[0], "running", "100.96.1.9")
	if revision(t, app) != before {
		t.Error("a cell status report bumped the revision")
	}

	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "192-168-64-10.sslip.io"})
	mustCreate(t, app, "platform_config", map[string]any{"key": "edge.tls_ask_url", "scope": "global", "value": "http://127.0.0.1:3000/internal/tls/ask"})
	edge := mustCreate(t, app, "edges", map[string]any{"name": "vm1", "admin_url": "http://127.0.0.1:2019"})
	cfg, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	nsRecord, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	for _, want := range []string{
		`"` + serviceHost("hello", slugOf(t, app, svc.GetString("namespace")), "192-168-64-10.sslip.io") + `"`,
		`"dial":"100.96.1.9:3000"`, `"listen":"127.0.0.1:2019"`, `":443"`, `"module":"internal"`,
		`"X-Angel-Service-Name":["hello"]`, `"X-Angel-Service-Id":["` + svc.Id + `"]`,
		`"filename":"{env.ANGEL_CADDY_LOG_DIR}/caddy-access.log"`,
		`"include":["http.log.access"]`,
	} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("caddy config is missing %s", want)
		}
	}
	if strings.Count(string(cfg), `"@id":"http-svc-`+svc.Id+`"`) != 1 || strings.Count(string(cfg), `"@id":"https-svc-`+svc.Id+`"`) != 1 {
		t.Error("route @ids must be unique across servers")
	}
	for key, value := range map[string]string{
		"logs_account_id": fmt.Sprint(nsRecord.GetInt("logs_account_id")),
		"namespace_id":    svc.GetString("namespace"),
		"service_id":      svc.Id,
		"service_name":    svc.GetString("name"),
	} {
		marker := `"handler":"log_append","key":"` + key + `","value":"` + value + `"`
		if got := strings.Count(string(cfg), marker); got != 2 {
			t.Errorf("%s access-log field appears %d times, want once per HTTP server", key, got)
		}
	}
}

func TestCaddyAccessLogsCentralized(t *testing.T) {
	app := newApp(t)
	first, _, _ := deployFixture(t, app, 1)
	firstNS, _ := app.FindRecordById("namespaces", first.GetString("namespace"))
	secondUser, _ := newUser(t, app, "frank")
	secondNS, _ := app.FindFirstRecordByData("namespaces", "personal_for", secondUser.Id)
	second := mustCreate(t, app, "services", map[string]any{
		"namespace": secondNS.Id, "name": "second", "type": "web", "repo_url": "https://git.example.com/second.git",
		"runtime": first.GetString("runtime"), "entrypoint": "./second", "tier": first.GetString("tier"),
	})
	mustCreate(t, app, "services", map[string]any{
		"namespace": firstNS.Id, "name": "sibling", "type": "web", "repo_url": "https://git.example.com/sibling.git",
		"runtime": first.GetString("runtime"), "entrypoint": "./sibling", "tier": first.GetString("tier"),
	})
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "apps.example"})
	mustCreate(t, app, "platform_config", map[string]any{"key": "edge.tls_ask_url", "scope": "global", "value": "http://127.0.0.1:3000/internal/tls/ask"})
	edge := mustCreate(t, app, "edges", map[string]any{"name": "edge1", "admin_url": "http://127.0.0.1:2019"})

	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Logging struct {
			Logs map[string]struct {
				Include []string `json:"include"`
				Exclude []string `json:"exclude"`
				Writer  struct {
					Output   string `json:"output"`
					Filename string `json:"filename"`
					Roll     *bool  `json:"roll"`
				} `json:"writer"`
			} `json:"logs"`
		} `json:"logging"`
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Logs struct {
						DefaultLoggerName string            `json:"default_logger_name"`
						LoggerNames       map[string]string `json:"logger_names"`
					} `json:"logs"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Logging.Logs) != 2 { // process/admin output and one centralized access file
		t.Fatalf("logs = %v", cfg.Logging.Logs)
	}
	if got := cfg.Logging.Logs["default"].Exclude; len(got) != 1 || got[0] != "http.log.access" {
		t.Fatalf("default excludes = %v", got)
	}
	log, ok := cfg.Logging.Logs["access"]
	if !ok || len(log.Include) != 1 || log.Include[0] != "http.log.access" ||
		log.Writer.Output != "file" ||
		log.Writer.Filename != "{env.ANGEL_CADDY_LOG_DIR}/caddy-access.log" ||
		log.Writer.Roll == nil || *log.Writer.Roll {
		t.Errorf("access log = %+v", log)
	}
	for serverName, server := range cfg.Apps.HTTP.Servers {
		if server.Logs.DefaultLoggerName != "" || len(server.Logs.LoggerNames) != 0 {
			t.Errorf("%s logs = default %q, hosts %v", serverName, server.Logs.DefaultLoggerName, server.Logs.LoggerNames)
		}
	}
	// Services without a running cell still get their identity before Caddy emits the 503.
	for key, value := range map[string]string{
		"logs_account_id": fmt.Sprint(secondNS.GetInt("logs_account_id")),
		"namespace_id":    second.GetString("namespace"),
		"service_id":      second.Id,
		"service_name":    second.GetString("name"),
	} {
		marker := `"handler":"log_append","key":"` + key + `","value":"` + value + `"`
		if got := strings.Count(string(raw), marker); got != 2 {
			t.Errorf("unavailable service %s access-log field appears %d times, want once per HTTP server", key, got)
		}
	}
	if got := strings.Count(string(raw), `"handler":"log_append","key":"logs_account_id","value":"0"`); got != 2 {
		t.Errorf("platform access-log account field appears %d times, want once per HTTP server", got)
	}
}

func TestEdgeServiceProxy(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	if len(cells) != 1 {
		t.Fatalf("cells = %d", len(cells))
	}
	setCellState(t, app, cells[0], "running", "100.96.1.9")
	idle := mustCreate(t, app, "services", map[string]any{
		"namespace": svc.GetString("namespace"), "name": "idle", "type": "web",
		"repo_url": "https://git.example.com/idle.git", "runtime": svc.GetString("runtime"),
		"entrypoint": "./idle", "tier": svc.GetString("tier"),
	})
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "apps.example"})
	mustCreate(t, app, "platform_config", map[string]any{"key": "edge.tls_ask_url", "scope": "global", "value": "http://127.0.0.1:3000/internal/tls/ask"})
	hidden := mustCreate(t, app, "edge_configs", map[string]any{
		"name": "proxy", "hidden": true, "default_enabled": true,
		"config": map[string]any{
			"flush_interval": -1,
			"transport":      map[string]any{"versions": []any{"1.1"}},
			"headers": map[string]any{"response": map[string]any{
				"delete": []any{"Via"},
				"set":    map[string]any{"Server": []any{"angelcloud"}},
			}},
		},
	})
	edge := mustCreate(t, app, "edges", map[string]any{"name": "edge1", "admin_url": "http://127.0.0.1:2019"})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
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
	var running, stopped int
	for _, server := range doc.Apps.HTTP.Servers {
		for _, route := range server.Routes {
			var last map[string]any
			if len(route.Handle) == 0 {
				continue
			}
			if err := json.Unmarshal(route.Handle[len(route.Handle)-1], &last); err != nil {
				t.Fatal(err)
			}
			switch {
			case strings.Contains(route.ID, svc.Id):
				running++
				if last["handler"] != "reverse_proxy" || last["flush_interval"] != float64(-1) {
					t.Fatalf("proxy = %v", last)
				}
				transport, _ := last["transport"].(map[string]any)
				versions, _ := transport["versions"].([]any)
				if len(versions) != 1 || versions[0] != "1.1" {
					t.Fatalf("transport = %v", last["transport"])
				}
				if _, ok := last["upstreams"]; !ok {
					t.Fatal("upstreams missing")
				}
				headers, _ := last["headers"].(map[string]any)
				request, _ := headers["request"].(map[string]any)
				set, _ := request["set"].(map[string]any)
				if _, ok := set["X-Angel-Service-Name"]; !ok {
					t.Fatalf("identity headers = %v", headers)
				}
				response, _ := headers["response"].(map[string]any)
				deleted, _ := response["delete"].([]any)
				server, _ := response["set"].(map[string]any)["Server"].([]any)
				if len(deleted) != 1 || deleted[0] != "Via" || len(server) != 1 || server[0] != "angelcloud" {
					t.Fatalf("response headers = %v", response)
				}
			case strings.Contains(route.ID, idle.Id):
				stopped++
				// The seeded unavailable page is served by the servers' error routes.
				if last["handler"] != "error" || last["status_code"] != float64(503) || last["flush_interval"] != nil {
					t.Fatalf("idle = %v", last)
				}
			}
		}
	}
	if running != 2 || stopped != 2 {
		t.Fatalf("running routes %d, idle routes %d", running, stopped)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	idle, _ = app.FindRecordById("services", idle.Id)
	if !slices.Contains(svc.GetStringSlice("edge_configs"), hidden.Id) || !slices.Contains(idle.GetStringSlice("edge_configs"), hidden.Id) {
		t.Fatal("a hidden default config was not attached")
	}
	svc.Set("edge_configs", []string{})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	raw, err = renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"flush_interval":-1`) || strings.Contains(string(raw), `"Server":["angelcloud"]`) {
		t.Fatal("removing the relation left the proxy config in place")
	}

	if _, err := create(t, app, "edge_configs", map[string]any{
		"name": "bad-list", "hidden": true, "config": []any{"no"},
	}); err == nil {
		t.Fatal("accepted a non-object hidden config")
	}
	if _, err := create(t, app, "edge_configs", map[string]any{
		"name": "bad-reserved", "hidden": true,
		"config": map[string]any{"upstreams": []any{}},
	}); err == nil {
		t.Fatal("accepted reserved proxy fields")
	}
	if _, err := create(t, app, "edge_configs", map[string]any{
		"name": "bad-request", "hidden": true,
		"config": map[string]any{"headers": map[string]any{"request": map[string]any{"set": map[string]any{}}}},
	}); err == nil {
		t.Fatal("accepted headers.request")
	}
}

func TestProxyFieldConfig(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	setCellState(t, app, cells[0], "running", "100.96.1.9")
	saved := mustCreate(t, app, "edge_configs", map[string]any{
		"name": "headers",
		"config": map[string]any{
			"handle_response": []any{map[string]any{
				"routes": []any{map[string]any{
					"handle": []any{
						map[string]any{"handler": "headers", "response": map[string]any{
							"deferred": true,
							"delete":   []any{"Via"},
						}},
						map[string]any{"handler": "copy_response"},
					},
				}},
			}},
			"headers": map[string]any{"response": map[string]any{"set": map[string]any{
				"Server": []any{"angelcloud"},
			}}},
		},
	})
	if saved.GetBool("hidden") {
		t.Fatal("proxy fields were forced hidden")
	}
	saved.Set("hidden", true)
	if err := app.Save(saved); err != nil {
		t.Fatal(err)
	}
	saved.Set("hidden", false)
	if err := app.Save(saved); err != nil {
		t.Fatal(err)
	}
	saved, _ = app.FindRecordById("edge_configs", saved.Id)
	if saved.GetBool("hidden") {
		t.Fatal("unhiding did not stick")
	}
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "apps.example"})
	mustCreate(t, app, "platform_config", map[string]any{"key": "edge.tls_ask_url", "scope": "global", "value": "http://127.0.0.1:3000/internal/tls/ask"})
	edge := mustCreate(t, app, "edges", map[string]any{"name": "edge1", "admin_url": "http://127.0.0.1:2019"})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"handler":"copy_response"`) {
		t.Fatal("an unattached proxy config was merged")
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("edge_configs", []string{saved.Id})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	raw, err = renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	proxy := routeHandlerNames(t, raw, "https-svc-"+svc.Id)
	if proxy[len(proxy)-1] != "reverse_proxy" || slices.Contains(proxy, "copy_response") {
		t.Fatalf("route = %v", proxy)
	}
	if !strings.Contains(string(raw), `"handler":"copy_response"`) || !strings.Contains(string(raw), `"Server":["angelcloud"]`) {
		t.Fatal("proxy fields were not merged onto reverse_proxy")
	}
}

func TestEdgeConfigHandlers(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	if len(cells) != 1 {
		t.Fatalf("cells = %d", len(cells))
	}
	setCellState(t, app, cells[0], "running", "100.96.1.9")
	waf := mustCreate(t, app, "edge_configs", map[string]any{
		"name":   "waf",
		"config": map[string]any{"handler": "coraza", "directives": "SecRuleEngine On"},
	})
	mustCreate(t, app, "edge_configs", map[string]any{
		"name":   "skip",
		"config": map[string]any{"handler": "skipme"},
	})
	list := mustCreate(t, app, "edge_configs", map[string]any{
		"name":   "aaa",
		"config": []any{map[string]any{"handler": "headers"}},
	})
	idle := mustCreate(t, app, "services", map[string]any{
		"namespace": svc.GetString("namespace"), "name": "idle", "type": "web",
		"repo_url": "https://git.example.com/idle.git", "runtime": svc.GetString("runtime"),
		"entrypoint": "./idle", "tier": svc.GetString("tier"),
	})
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("edge_configs", []string{waf.Id, list.Id})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	idle, _ = app.FindRecordById("services", idle.Id)
	idle.Set("edge_configs", []string{waf.Id})
	if err := app.Save(idle); err != nil {
		t.Fatal(err)
	}
	if _, err := create(t, app, "edge_configs", map[string]any{
		"name":   "bad",
		"config": "nope",
	}); err == nil {
		t.Fatal("accepted a config that is not an object")
	}

	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "apps.example"})
	mustCreate(t, app, "platform_config", map[string]any{"key": "edge.tls_ask_url", "scope": "global", "value": "http://127.0.0.1:3000/internal/tls/ask"})
	edge := mustCreate(t, app, "edges", map[string]any{"name": "edge1", "admin_url": "http://127.0.0.1:2019"})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"handler":"skipme"`) {
		t.Fatal("unattached handler was inserted")
	}
	running := routeHandlerNames(t, raw, "https-svc-"+svc.Id)
	if !slices.Equal(running, []string{"log_append", "log_append", "log_append", "log_append", "headers", "coraza", "reverse_proxy"}) {
		t.Fatalf("running route = %v", running)
	}
	stopped := routeHandlerNames(t, raw, "https-svc-"+idle.Id)
	if !slices.Equal(stopped, []string{"log_append", "log_append", "log_append", "log_append", "coraza", "error"}) {
		t.Fatalf("idle route = %v", stopped)
	}
}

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
	svc, _, _ := deployFixture(t, app, 1)
	waf := mustCreate(t, app, "edge_configs", map[string]any{
		"name": "waf", "default_enabled": true,
		"config": map[string]any{"handler": "coraza"},
	})
	svc, _ = app.FindRecordById("services", svc.Id)
	if !slices.Contains(svc.GetStringSlice("edge_configs"), waf.Id) {
		t.Fatal("a new default config was not attached to existing services")
	}
	off := mustCreate(t, app, "edge_configs", map[string]any{
		"name": "off", "default_enabled": false,
		"config": map[string]any{"handler": "skipme"},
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

func TestEdgeCaddyApps(t *testing.T) {
	app := newApp(t)
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "apps.example"})
	mustCreate(t, app, "platform_config", map[string]any{"key": "edge.tls_ask_url", "scope": "global", "value": "http://127.0.0.1:3000/internal/tls/ask"})
	edge := mustCreate(t, app, "edges", map[string]any{
		"name": "edge1", "admin_url": "http://127.0.0.1:2019",
		"caddy_apps": map[string]any{"crowdsec": map[string]any{
			"api_url": "http://127.0.0.1:8080", "api_key": "literal",
			"appsec_url": "http://127.0.0.1:7422", "enable_caddy_error": true,
		}},
	})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Apps map[string]map[string]any `json:"apps"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	crowdsec := doc.Apps["crowdsec"]
	if crowdsec["api_key"] != "literal" || doc.Apps["http"] == nil || doc.Apps["tls"] == nil {
		t.Fatalf("apps = %v", doc.Apps)
	}
	if _, err := create(t, app, "edges", map[string]any{
		"name": "bad-http", "admin_url": "http://127.0.0.1:2019",
		"caddy_apps": map[string]any{"http": map[string]any{}},
	}); err == nil {
		t.Fatal("accepted a caddy app named http")
	}
	if _, err := create(t, app, "edges", map[string]any{
		"name": "bad-listen", "admin_url": "http://127.0.0.1:2019",
		"caddy_apps": map[string]any{"http": map[string]any{"servers": map[string]any{
			"srv0": map[string]any{"listen": []string{":80"}},
		}}},
	}); err == nil {
		t.Fatal("accepted an http server listen override")
	}

	cf := mustCreate(t, app, "edges", map[string]any{
		"name": "cf", "admin_url": "http://127.0.0.1:2019",
		"caddy_apps": map[string]any{"http": map[string]any{"servers": map[string]any{"srv0": map[string]any{
			"trusted_proxies":   map[string]any{"source": "cloudflare", "interval": "12h", "timeout": "15s"},
			"client_ip_headers": []string{"CF-Connecting-IP"},
		}}}},
	})
	raw, err = renderCaddyConfig(app, cf)
	if err != nil {
		t.Fatal(err)
	}
	var rendered struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes          []any          `json:"routes"`
					Listen          []string       `json:"listen"`
					TrustedProxies  map[string]any `json:"trusted_proxies"`
					ClientIPHeaders []string       `json:"client_ip_headers"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &rendered); err != nil {
		t.Fatal(err)
	}
	if len(rendered.Apps.HTTP.Servers) == 0 {
		t.Fatalf("http servers missing: %s", raw)
	}
	for name, srv := range rendered.Apps.HTTP.Servers {
		if srv.TrustedProxies["source"] != "cloudflare" || srv.TrustedProxies["interval"] != "12h" || srv.TrustedProxies["timeout"] != "15s" {
			t.Errorf("%s trusted_proxies = %v", name, srv.TrustedProxies)
		}
		if len(srv.ClientIPHeaders) != 1 || srv.ClientIPHeaders[0] != "CF-Connecting-IP" {
			t.Errorf("%s client_ip_headers = %v", name, srv.ClientIPHeaders)
		}
		if len(srv.Routes) == 0 || len(srv.Listen) == 0 {
			t.Errorf("%s lost its rendered routes or listener", name)
		}
	}
}

func TestEdgeAdminBlock(t *testing.T) {
	app := newApp(t)
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "apps.example"})
	edge := mustCreate(t, app, "edges", map[string]any{
		"name": "edge1", "admin_url": "http://127.0.0.1:2019",
		"admin_block": map[string]any{"listen": "127.0.0.1:2019", "enforce_origin": false},
	})
	mustCreate(t, app, "edge_configs", map[string]any{
		"name": "plain", "config": map[string]any{"handler": "skipme"},
	})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Admin map[string]any `json:"admin"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Admin["listen"] != "127.0.0.1:2019" || doc.Admin["enforce_origin"] != false || doc.Admin["origins"] != nil {
		t.Fatalf("admin = %v", doc.Admin)
	}
	if strings.Contains(string(raw), `"handler":"skipme"`) {
		t.Fatal("an unattached handler was inserted")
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
				if sc.ReleaseID == rel.Id && (sc.Env["GREETING"] != "hi" || sc.Env["API_TOKEN"] != "s3cret" || sc.Env["LANG"] != "C.UTF-8") {
					t.Errorf("cell env = %v; user vars must override the runtime's", sc.Env)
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
				`"example_build_script":"npm install\nnpm run build"`, `"example_build_script_prefill":true`, `"example_entrypoint_editor":"node server.js"`,
				`"required_envs":{"POSTGRES_PASSWORD":{"secret":true,"description":"Superuser password"},"POSTGRES_USER":{"secret":false,"description":"Database role","default":"postgres"}}`},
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
			},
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

func TestServiceHost(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	ns := svc.GetString("namespace")
	slug := slugOf(t, app, ns)
	const domain = "apps.example"
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": domain})

	host := serviceHost("hello", slug, domain)
	found, err := webServiceByHost(app, host, domain)
	if err != nil || found == nil || found.Id != svc.Id {
		t.Fatalf("host %s resolved to %v, %v", host, found, err)
	}
	if got, _ := webServiceByHost(app, "hello."+domain, domain); got != nil {
		t.Error("a hostname without the namespace slug was accepted")
	}
	if got, _ := webServiceByHost(app, "hello--"+slug+"."+domain, domain); got != nil {
		t.Error("the old one-label hostname was accepted")
	}
	if got, _ := webServiceByHost(app, "hello."+slug+".other.example", domain); got != nil {
		t.Error("a hostname on another domain was accepted")
	}

	// my-app.erin is my-app in erin, not my in a namespace named app.erin.
	mine := map[string]any{"namespace": ns, "name": "my-app", "type": "web", "repo_url": "https://git.example.com/hello.git",
		"runtime": svc.GetString("runtime"), "entrypoint": "./bin/hello", "tier": svc.GetString("tier")}
	myApp := mustCreate(t, app, "services", mine)
	if got, _ := webServiceByHost(app, serviceHost("my-app", slug, domain), domain); got == nil || got.Id != myApp.Id {
		t.Fatalf("hyphenated name resolved to %v", got)
	}

	// A hyphen can sit in either label. The dot keeps the two addresses apart.
	acme := mustCreate(t, app, "namespaces", map[string]any{"slug": "acme", "kind": "shared"})
	dashed := mustCreate(t, app, "namespaces", map[string]any{"slug": "app-acme", "kind": "shared"})
	shared := map[string]any{"namespace": acme.Id, "name": "web-app", "type": "web", "repo_url": "https://git.example.com/hello.git",
		"runtime": svc.GetString("runtime"), "entrypoint": "./bin/hello", "tier": svc.GetString("tier")}
	first := mustCreate(t, app, "services", shared)
	shared["namespace"] = dashed.Id
	shared["name"] = "web"
	second := mustCreate(t, app, "services", shared)
	if got, _ := webServiceByHost(app, serviceHost("web-app", "acme", domain), domain); got == nil || got.Id != first.Id {
		t.Fatalf("web-app.acme resolved to %v", got)
	}
	if got, _ := webServiceByHost(app, serviceHost("web", "app-acme", domain), domain); got == nil || got.Id != second.Id {
		t.Fatalf("web.app-acme resolved to %v", got)
	}

	// Two characters are still refused. The name pattern stays at least 3.
	shared["name"] = "db"
	if _, err := create(t, app, "services", shared); err == nil || !strings.Contains(err.Error(), "at least 3") {
		t.Errorf("a 2-character name: %v", err)
	}
	if _, _, ok := serviceNames("db.acme."+domain, domain); ok {
		t.Error("db.acme was read as a service hostname")
	}
	if _, _, ok := serviceNames("db--acme."+domain, domain); ok {
		t.Error("the old one-label form was read as a service hostname")
	}
	shared["name"] = "dbx"
	if _, err := create(t, app, "services", shared); err != nil {
		t.Errorf("a 3-character name: %v", err)
	}
	if _, err := create(t, app, "namespaces", map[string]any{"slug": "a--b", "kind": "shared"}); err == nil {
		t.Error("a slug containing -- was accepted")
	}
	if _, err := newUser(t, app, "a--b"); err == nil {
		t.Error("a handle containing -- was accepted")
	}

	bob, err := newUser(t, app, "bob")
	if err != nil {
		t.Fatal(err)
	}
	bobNS, err := app.FindFirstRecordByData("namespaces", "personal_for", bob.Id)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]any{"namespace": bobNS.Id, "name": "hello", "type": "web", "repo_url": "https://git.example.com/hello.git",
		"runtime": svc.GetString("runtime"), "entrypoint": "./bin/hello", "tier": svc.GetString("tier")}
	mustCreate(t, app, "services", fields)
	fields["namespace"] = ns
	if _, err := create(t, app, "services", fields); err == nil {
		t.Error("two services in one namespace got the same name")
	}
	fields["name"] = strings.Repeat("a", 51)
	if _, err := create(t, app, "services", fields); err == nil {
		t.Error("a 51-character service name was accepted")
	}
	fields["name"] = strings.Repeat("a", 50)
	mustCreate(t, app, "services", fields)
	if _, err := create(t, app, "namespaces", map[string]any{"slug": strings.Repeat("n", 25), "kind": "shared"}); err == nil {
		t.Error("a 25-character slug was accepted")
	}
	if _, err := newUser(t, app, strings.Repeat("h", 25)); err == nil {
		t.Error("a 25-character handle was accepted")
	}
	mustCreate(t, app, "namespaces", map[string]any{"slug": strings.Repeat("n", 24), "kind": "shared"})

	edge := mustCreate(t, app, "edges", map[string]any{"name": "edge1", "admin_url": "http://127.0.0.1:2019"})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{ns, bobNS.Id} {
		want := serviceHost("hello", slugOf(t, app, id), domain)
		if !strings.Contains(string(raw), `"`+want+`"`) {
			t.Errorf("missing %s: %s", want, raw)
		}
	}
}

func TestEdgeBehindCloudflare(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	setCellState(t, app, cells[0], "running", "100.96.1.3")
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "apps.example"})
	mustCreate(t, app, "platform_config", map[string]any{"key": "console.host", "scope": "global", "value": "console.apps.example"})
	edge := mustCreate(t, app, "edges", map[string]any{
		"name": "edge1", "admin_url": "http://127.0.0.1:2019",
		"tls_certificate": "/data/certs/apps.crt", "tls_key": "/data/certs/apps.pem",
		"console_upstream": "127.0.0.1:3000",
		"caddy_apps": map[string]any{"http": map[string]any{"servers": map[string]any{"srv0": map[string]any{
			"trusted_proxies":   map[string]any{"source": "cloudflare", "interval": "12h", "timeout": "15s"},
			"client_ip_headers": []string{"CF-Connecting-IP"},
		}}}},
	})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes           []map[string]any `json:"routes"`
					TrustedProxies   map[string]any   `json:"trusted_proxies"`
					ClientIPHeaders  []string         `json:"client_ip_headers"`
					TLSConnPolicies  []any            `json:"tls_connection_policies"`
					AutomaticHTTPS   map[string]any   `json:"automatic_https"`
					ListenerWrappers []any            `json:"listener_wrappers"`
				} `json:"servers"`
			} `json:"http"`
			TLS map[string]any `json:"tls"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	https := cfg.Apps.HTTP.Servers["https"]
	if https.TLSConnPolicies == nil || https.AutomaticHTTPS["disable"] != true {
		t.Errorf("certificate files should switch automatic HTTPS off and enable TLS: %s", raw)
	}
	if _, onDemand := cfg.Apps.TLS["automation"]; onDemand || cfg.Apps.TLS["certificates"] == nil {
		t.Errorf("tls app = %v", cfg.Apps.TLS)
	}
	for name, srv := range cfg.Apps.HTTP.Servers {
		if srv.TrustedProxies["source"] != "cloudflare" || len(srv.ClientIPHeaders) != 1 || srv.ClientIPHeaders[0] != "CF-Connecting-IP" {
			t.Errorf("%s server: trusted proxies %v, headers %v", name, srv.TrustedProxies, srv.ClientIPHeaders)
		}
		if first := srv.Routes[0]["@id"]; first != name+"-console" {
			t.Errorf("%s server: the console route must come first, got %v", name, first)
		}
	}
	host := serviceHost(svc.GetString("name"), slugOf(t, app, svc.GetString("namespace")), "apps.example")
	if !strings.Contains(string(raw), `"`+host+`"`) || strings.Contains(string(raw), `"hello.apps.example"`) || !strings.Contains(string(raw), `"dial":"127.0.0.1:3000"`) {
		t.Errorf("missing service or console route: %s", raw)
	}

	// "console" can't be taken by a service.
	ns := svc.GetString("namespace")
	if _, err := create(t, app, "services", map[string]any{"namespace": ns, "name": "console", "type": "web", "repo_url": "https://git.example.com/c.git",
		"runtime": svc.GetString("runtime"), "entrypoint": "./c", "tier": svc.GetString("tier")}); err == nil {
		t.Error("a service named console was accepted")
	}
}

func TestEdgeWildcardDNS(t *testing.T) {
	app := newApp(t)
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "in.angelcloud.example"})
	mustCreate(t, app, "platform_config", map[string]any{"key": "console.host", "scope": "global", "value": "angelcloud.example"})
	if _, err := create(t, app, "edges", map[string]any{"name": "leaky", "admin_url": "http://127.0.0.1:2019",
		"tls_dns_provider": map[string]any{"name": "cloudflare", "api_token": "cfat_not_a_placeholder"}}); err == nil {
		t.Error("a literal API token was saved on an edge")
	}
	edge := mustCreate(t, app, "edges", map[string]any{"name": "edge1", "admin_url": "http://127.0.0.1:2019", "acme_email": "ops@example.com",
		"tls_dns_provider": map[string]any{"name": "cloudflare", "api_token": "{env.CLOUDFLARE_API_TOKEN}"}, "console_upstream": "127.0.0.1:3000"})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Apps struct {
			TLS struct {
				Certificates struct {
					Automate []string `json:"automate"`
				} `json:"certificates"`
				Automation struct {
					Policies []struct {
						Subjects []string         `json:"subjects"`
						Issuers  []map[string]any `json:"issuers"`
					} `json:"policies"`
				} `json:"automation"`
			} `json:"tls"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Apps.TLS.Certificates.Automate) != 1 || cfg.Apps.TLS.Certificates.Automate[0] != "angelcloud.example" ||
		len(cfg.Apps.TLS.Automation.Policies) != 1 || !slices.Equal(cfg.Apps.TLS.Automation.Policies[0].Subjects, []string{"angelcloud.example"}) {
		t.Fatalf("tls without a web service = %+v", cfg.Apps.TLS)
	}
	svc, _, _ := deployFixture(t, app, 1)
	workerNS := mustCreate(t, app, "namespaces", map[string]any{"slug": "workers", "kind": "shared"})
	mustCreate(t, app, "services", map[string]any{"namespace": workerNS.Id, "name": "clock", "type": "worker", "repo_url": "https://git.example.com/clock.git",
		"runtime": svc.GetString("runtime"), "entrypoint": "./bin/clock", "tier": svc.GetString("tier")})
	raw, err = renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	want := []string{"*.erin.in.angelcloud.example", "angelcloud.example"}
	if !slices.Equal(cfg.Apps.TLS.Certificates.Automate, want) || len(cfg.Apps.TLS.Automation.Policies) != 1 || !slices.Equal(cfg.Apps.TLS.Automation.Policies[0].Subjects, want) {
		t.Fatalf("tls = %+v", cfg.Apps.TLS)
	}
	issuer := cfg.Apps.TLS.Automation.Policies[0].Issuers[0]
	if issuer["module"] != "acme" || issuer["email"] != "ops@example.com" || !strings.Contains(string(raw), `"api_token":"{env.CLOUDFLARE_API_TOKEN}"`) {
		t.Errorf("issuer = %v", issuer)
	}
	if !coveredBy("console.in.angelcloud.example", "in.angelcloud.example") || coveredBy("a.b.in.angelcloud.example", "in.angelcloud.example") {
		t.Error("coveredBy")
	}
}

// Recording an edge's status after a push must not wake the edge reconciler, or it pushes
// again at once, forever.
func TestEdgeStatusDoesNotWakeReconciler(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)
	edge := mustCreate(t, app, "edges", map[string]any{"name": "edge1", "admin_url": "http://127.0.0.1:2019"})
	woke := p.edgeNotifier.wait()
	if err := recordEdgeStatus(app, edge.Id, 7, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-woke:
		t.Fatal("recording edge status woke the reconciler")
	default:
	}
	edge, _ = app.FindRecordById("edges", edge.Id)
	if edge.GetInt("applied_revision") != 7 || edge.GetDateTime("last_contact").IsZero() || edge.GetString("last_error") != "" {
		t.Errorf("edge status = %v", edge.FieldsData())
	}
	if err := recordEdgeStatus(app, edge.Id, 8, errors.New("caddy /load: 400")); err != nil {
		t.Fatal(err)
	}
	edge, _ = app.FindRecordById("edges", edge.Id)
	if edge.GetInt("applied_revision") != 7 || edge.GetString("last_error") != "caddy /load: 400" {
		t.Errorf("a failed push should keep the last applied revision and record the error: %v", edge.FieldsData())
	}
}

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

func TestApplications(t *testing.T) {
	app := newApp(t)
	web, _, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	tier, _ := app.FindRecordById("tiers", web.GetString("tier"))
	pg := mustCreate(t, app, "runtimes", map[string]any{"name": "postgres", "display_name": "PostgreSQL", "application": true,
		"entrypoint": "/usr/local/bin/angel-postgres", "default_port": 5432, "private": true,
		"base_packages": []string{"FreeBSD-set-minimal-jail"}, "packages": []string{"postgresql18-server"}, "pools": []string{tierPool(app, tier)}, "enabled": true})
	v, _ := app.FindFirstRecordByData("runtime_versions", "runtime", pg.Id)
	v.Set("status", "ready")
	if err := app.Save(v); err != nil {
		t.Fatal(err)
	}
	ns := web.GetString("namespace")

	// The application's command wins, there's no repository, and the port is private.
	db := mustCreate(t, app, "services", map[string]any{"namespace": ns, "name": "pgdb", "type": "web", "runtime": pg.Id, "tier": tier.Id,
		"entrypoint": "rm -rf /", "repo_url": "https://git.example.com/x.git", "build_script": "make",
		"compiled": true, "target_binary": "bin/server"})
	db, _ = app.FindRecordById("services", db.Id)
	if db.GetString("entrypoint") != "/usr/local/bin/angel-postgres" || plainField(t, app, "services", db.Id, "repo_url") != "" || db.GetString("build_script") != "" ||
		db.GetBool("compiled") || db.GetString("target_binary") != "" ||
		db.GetInt("port") != 5432 || db.GetString("type") != "private" {
		t.Fatalf("application service = %v", db.FieldsData())
	}
	// A required mount path is part of the application, not the template, and a volume has to use it.
	hash := pg.GetString("definition_hash")
	versionsBefore, _ := app.FindAllRecords("runtime_versions", dbx.HashExp{"runtime": pg.Id})
	pg.Set("required_mount_path", "/srv/data/")
	if err := app.Save(pg); err != nil {
		t.Fatal(err)
	}
	if pg.GetString("required_mount_path") != "data" || pg.GetString("definition_hash") != hash {
		t.Fatalf("required mount path = %q, hash changed %v", pg.GetString("required_mount_path"), pg.GetString("definition_hash") != hash)
	}
	if versions, _ := app.FindAllRecords("runtime_versions", dbx.HashExp{"runtime": pg.Id}); len(versions) != len(versionsBefore) {
		t.Error("setting a required mount path queued a runtime build")
	}
	pg.Set("required_mount_path", "../etc")
	if err := app.Save(pg); err == nil {
		t.Error("an application accepted a mount path outside /srv")
	}
	webRuntime, _ := app.FindRecordById("runtimes", web.GetString("runtime"))
	webRuntime.Set("required_mount_path", "data")
	if err := app.Save(webRuntime); err == nil {
		t.Error("a runtime required a mount path")
	}
	// Other services still need a repository, and can't be private.
	if _, err := create(t, app, "services", map[string]any{"namespace": ns, "name": "norepo", "type": "web", "runtime": web.GetString("runtime"), "tier": tier.Id, "entrypoint": "./x"}); err == nil {
		t.Error("a service without a repository was accepted")
	}
	if _, err := create(t, app, "services", map[string]any{"namespace": ns, "name": "sneaky", "type": "private", "port": 5432, "runtime": web.GetString("runtime"), "tier": tier.Id,
		"entrypoint": "./x", "repo_url": "https://git.example.com/x.git"}); err == nil {
		t.Error("a non-application private service was accepted")
	}

	// Deploying it starts the cells straight away: nothing to check out.
	(&tests.ApiScenario{
		Method:                http.MethodPost,
		URL:                   "/api/services/" + db.Id + "/deploy",
		Headers:               map[string]string{"Authorization": userToken(t, app, "erin")},
		TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
		ExpectedStatus:        200,
		ExpectedContent:       []string{`"status":"rolling_out"`, "Starting PostgreSQL"},
		DisableTestAppCleanup: true,
	}).Test(t)
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": db.Id})
	if len(cells) != 1 {
		t.Fatalf("cells = %d", len(cells))
	}
	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range snap.Cells {
		if c.ID == cells[0].Id && (!c.Application || c.Port != 5432 || c.Entrypoint != "/usr/local/bin/angel-postgres" || c.Env["PORT"] != "5432") {
			t.Errorf("application cell = %+v", c)
		}
	}
	// A private service never gets a public route.
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "apps.example"})
	mustCreate(t, app, "platform_config", map[string]any{"key": "edge.tls_ask_url", "scope": "global", "value": "http://127.0.0.1:3000/internal/tls/ask"})
	edge := mustCreate(t, app, "edges", map[string]any{"name": "e", "admin_url": "http://127.0.0.1:2019"})
	if cfg, _ := renderCaddyConfig(app, edge); strings.Contains(string(cfg), serviceHost(db.GetString("name"), slugOf(t, app, db.GetString("namespace")), "apps.example")) {
		t.Error("a private service got a public route")
	}
	if _, err := create(t, app, "volumes", map[string]any{"namespace": ns, "name": "wrong", "pool": tierPool(app, tier), "size_mb": 64, "service": db.Id, "mount_path": "uploads"}); err == nil {
		t.Error("a volume was mounted somewhere other than the application's path")
	}
	mustCreate(t, app, "volumes", map[string]any{"namespace": ns, "name": "pgdata", "pool": tierPool(app, tier), "size_mb": 64, "service": db.Id, "mount_path": "data"})
}
