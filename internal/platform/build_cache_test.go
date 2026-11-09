package platform

import (
	"encoding/json"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"

	"angelcloud/backend/api"
)

func TestClearBuildCache(t *testing.T) {
	f := newBranchFixture(t)
	b := branchFromResult(t, f.app, f.create(t, `{"name":"hello-staging","ref":"staging"}`))
	if _, err := newUser(t, f.app, "outsider"); err != nil {
		t.Fatal(err)
	}
	out := jsonRequest(t, f.base, "POST", "/api/services/"+f.parent.Id+"/build-cache/clear", userToken(t, f.app, "outsider"), "")
	if out.status != 404 {
		t.Fatalf("outsider: %d %s", out.status, out.body)
	}
	cleared := jsonRequest(t, f.base, "POST", "/api/services/"+b.Id+"/build-cache/clear", f.token, "")
	if cleared.status != 204 {
		t.Fatalf("clear from a branch: %d %s", cleared.status, cleared.body)
	}
	parent, _ := f.app.FindRecordById("services", f.parent.Id)
	if parent.GetInt("build_cache_generation") != 1 {
		t.Fatalf("generation = %d", parent.GetInt("build_cache_generation"))
	}
	if b, _ := f.app.FindRecordById("services", b.Id); b.GetInt("build_cache_generation") != 0 {
		t.Fatal("a branch stored its own generation")
	}
	tier, err := f.app.FindRecordById("tiers", parent.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	tier.Set("enabled", false)
	if err := f.app.SaveNoValidate(tier); err != nil {
		t.Fatal(err)
	}
	again := jsonRequest(t, f.base, "POST", "/api/services/"+f.parent.Id+"/build-cache/clear", f.token, "")
	if again.status != 204 {
		t.Fatalf("clear with the tier disabled: %d %s", again.status, again.body)
	}
	parent, _ = f.app.FindRecordById("services", f.parent.Id)
	if parent.GetInt("build_cache_generation") != 2 {
		t.Fatalf("generation = %d", parent.GetInt("build_cache_generation"))
	}
	repo := api.Repo{NamespaceID: parent.GetString("namespace"), ServiceID: parent.Id}
	if err := attachGitReset(f.app, &repo, f.runner.Id); err != nil {
		t.Fatal(err)
	}
	if repo.BuildCacheGeneration != 2 {
		t.Fatalf("snapshot generation = %d", repo.BuildCacheGeneration)
	}
}

func TestBuildCacheUsage(t *testing.T) {
	app := newApp(t)
	svc, _, runner := deployFixture(t, app, 1)
	nsID := svc.GetString("namespace")
	pool := runner.GetString("pool")
	other := mustCreate(t, app, "runners", map[string]any{"name": "vm2", "pool": pool, "status": "ready", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
	runner.Set("repo_usage", map[string]any{nsID: map[string]any{
		"used":     1000,
		"services": map[string]int64{svc.Id: 1000},
		"caches":   map[string]int64{svc.Id: 400},
	}})
	other.Set("repo_usage", map[string]any{nsID: map[string]any{
		"used":     500,
		"services": map[string]int64{svc.Id: 500},
		"caches":   map[string]int64{svc.Id: 100},
	}})
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	if err := app.Save(other); err != nil {
		t.Fatal(err)
	}
	u, err := namespaceUsage(app, nsID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Repos) != 1 || u.Repos[0].Bytes != 1000 || len(u.BuildCaches) != 1 || u.BuildCaches[0].Bytes != 500 {
		t.Fatalf("usage = repos %+v caches %+v", u.Repos, u.BuildCaches)
	}
	if u.Repos[0].Bytes+u.BuildCaches[0].Bytes != 1500 {
		t.Fatalf("repos plus caches = %d, namespace bytes are 1500", u.Repos[0].Bytes+u.BuildCaches[0].Bytes)
	}

	runner.Set("repo_usage", map[string]any{nsID: map[string]any{
		"used":     150,
		"services": map[string]int64{svc.Id: 100},
		"caches":   map[string]int64{svc.Id: 150},
	}})
	other.Set("repo_usage", map[string]any{})
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	if err := app.Save(other); err != nil {
		t.Fatal(err)
	}
	u, err = namespaceUsage(app, nsID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Repos) != 0 || len(u.BuildCaches) != 1 || u.BuildCaches[0].Bytes != 150 {
		t.Fatalf("clamped usage = repos %+v caches %+v", u.Repos, u.BuildCaches)
	}
}

func TestBuildCacheSnapshot(t *testing.T) {
	f := newBranchFixture(t)
	parent, _ := f.app.FindRecordById("services", f.parent.Id)
	parent.Set("build_cache_generation", 4)
	parent.Set("build_script", "make")
	parent.Set("release", "")
	if err := f.app.Save(parent); err != nil {
		t.Fatal(err)
	}
	rels, _ := f.app.FindAllRecords("releases", dbx.HashExp{"service": parent.Id})
	for _, rel := range rels {
		rel.Set("status", "failed")
		if err := f.app.Save(rel); err != nil {
			t.Fatal(err)
		}
	}
	cells, _ := f.app.FindAllRecords("cells", dbx.HashExp{"service": parent.Id})
	for _, c := range cells {
		if err := f.app.Delete(c); err != nil {
			t.Fatal(err)
		}
	}
	stored, _ := f.app.FindRecordById("services", parent.Id)
	if stored.GetInt("build_cache_generation") != 4 {
		t.Fatalf("stored generation = %v", stored.Get("build_cache_generation"))
	}
	b := branchFromResult(t, f.app, f.create(t, `{"name":"hello-staging","ref":"staging"}`))
	snap, err := snapshot(f.app, f.runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	var branchRepo *api.Repo
	for i := range snap.Repos {
		if snap.Repos[i].ServiceID == parent.Id {
			t.Fatal("the parent has a repo entry with nothing on this runner")
		}
		if snap.Repos[i].ServiceID == b.Id {
			branchRepo = &snap.Repos[i]
		}
	}
	if branchRepo == nil || branchRepo.GitStore != parent.Id {
		t.Fatalf("branch repo = %+v", branchRepo)
	}
	var found bool
	for _, rel := range snap.Releases {
		if rel.ServiceID != b.Id {
			continue
		}
		found = true
		if rel.BuildCacheGeneration != 4 || rel.GitStore != parent.Id {
			t.Fatalf("branch release = %+v", rel)
		}
	}
	if !found {
		t.Fatal("branch release missing from the snapshot")
	}
}

func TestBuildCacheGenerationIsBackendOwned(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	res := jsonRequest(t, srv.URL, "PATCH", "/api/collections/services/records/"+svc.Id, token, `{"build_cache_generation":9}`)
	if res.status != 200 {
		t.Fatalf("update: %d %s", res.status, res.body)
	}
	saved, _ := app.FindRecordById("services", svc.Id)
	if saved.GetInt("build_cache_generation") != 0 {
		t.Fatalf("update stored %d", saved.GetInt("build_cache_generation"))
	}
	ns := svc.GetString("namespace")
	tier := svc.GetString("tier")
	runtime := svc.GetString("runtime")
	body := `{"namespace":"` + ns + `","name":"other","type":"web","repo_url":"https://git.example.com/other.git","runtime":"` + runtime + `","entrypoint":"./bin/other","tier":"` + tier + `","build_cache_generation":9}`
	created := jsonRequest(t, srv.URL, "POST", "/api/collections/services/records", token, body)
	if created.status != 200 {
		t.Fatalf("create: %d %s", created.status, created.body)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(created.body, &out); err != nil || out.ID == "" {
		t.Fatalf("create body: %v %s", err, created.body)
	}
	rec, _ := app.FindRecordById("services", out.ID)
	if rec.GetInt("build_cache_generation") != 0 {
		t.Fatalf("create stored %d", rec.GetInt("build_cache_generation"))
	}
}

func TestBuildCacheEnvsConfig(t *testing.T) {
	app := newApp(t)
	if _, err := create(t, app, "platform_config", map[string]any{"key": buildCacheEnvsKey, "scope": "global", "value": map[string]any{"not a name": "x"}}); err == nil {
		t.Fatal("a bad name was saved")
	}
	if _, err := create(t, app, "platform_config", map[string]any{"key": buildCacheEnvsKey, "scope": "global", "value": []any{"x"}}); err == nil {
		t.Fatal("an array was saved")
	}
	if _, err := create(t, app, "platform_config", map[string]any{"key": buildCacheEnvsKey, "scope": "global", "value": map[string]any{"npm_config_cache": 1}}); err == nil {
		t.Fatal("a number was saved")
	}
	empty := mustCreate(t, app, "platform_config", map[string]any{"key": buildCacheEnvsKey, "scope": "global", "value": map[string]string{}})
	if err := app.Delete(empty); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, app, "platform_config", map[string]any{"key": buildCacheEnvsKey, "scope": "global", "value": map[string]string{"npm_config_cache": "/var/cache/angel/npm"}})
}
