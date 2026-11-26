package platform

import (
	"encoding/json"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func TestDemoRenderAndCache(t *testing.T) {
	app := newApp(t)
	if html, err := RenderDemo(app); err != nil || html != "" {
		t.Fatalf("no bun runtime: got %q, %v", html, err)
	}
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "amd64", "cpu_overcommit": 1, "memory_overcommit": 1})
	mustCreate(t, app, "tiers", map[string]any{"name": "x1", "pool": pool.Id, "cpu": 0.5, "memory_mb": 512, "enabled": true, "public": true})
	bun := mustCreate(t, app, "runtimes", map[string]any{"name": "bun", "display_name": "Bun", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true})

	html, err := RenderDemo(app)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`action="/app/"`, `data-runtime="` + bun.Id + `"`, `data-filename="server.ts"`, `data-entrypoint="bun server.ts"`, `id="demo-code"`, `id="demo-build"`, `id="demo-cursor"`, "TypeScript", ">TS<", "<span>1</span>", "demo-method-GET", "/hello/:name", "demo-method-POST", "bun add elysia@rc", "Bun", "&#34;elysia&#34;"} {
		if !strings.Contains(html, want) {
			t.Errorf("demo form is missing %q", want)
		}
	}
	// Without JavaScript the form only opens the console: no field carries the code into a URL.
	if strings.Contains(html, " name=") || strings.Contains(html, " method=") {
		t.Error("demo form has a submitted field")
	}

	// Code that tries to close the textarea is escaped.
	setConfig(t, app, demoCodeKey, "</textarea><script>alert(1)</script>")
	html, _ = RenderDemo(app)
	if strings.Contains(html, "</textarea><script>") {
		t.Fatal("code was not escaped")
	}

	// A disabled runtime takes the demo off the page; the cache follows the change.
	bun.Set("enabled", false)
	if err := app.Save(bun); err != nil {
		t.Fatal(err)
	}
	if html, _ := RenderDemo(app); html != "" {
		t.Fatal("demo shown for a disabled runtime")
	}
}

func TestDemoConfigValidation(t *testing.T) {
	app := newApp(t)
	col, _ := app.FindCollectionByNameOrId("platform_config")
	for _, c := range []struct {
		key, scope, value string
	}{
		{demoFilenameKey, "global", `"../server.ts"`},
		{demoCodeKey, "global", `42`},
		{demoEntrypointKey, "global", `"` + strings.Repeat("x", 201) + `"`},
		{"services.demo.runtime", "global", `"node"`},
		{demoBuildKey, "runner:abc", `"bun install"`},
	} {
		r := core.NewRecord(col)
		r.Set("key", c.key)
		r.Set("scope", c.scope)
		r.Set("value", json.RawMessage(c.value))
		if err := app.Save(r); err == nil {
			t.Errorf("%s %s = %s was saved", c.scope, c.key, c.value)
		}
	}
	if runnerConfigKey(demoCodeKey) {
		t.Error("runners would receive the demo")
	}
}

func TestDemoRoutesAndAddress(t *testing.T) {
	got := DemoRoutes("new Elysia()\n  .get(\"/\", () => 1)\n  .get('/hello/:name', h)\n  .post(\n    `/echo`,\n    {}, h)\n  .all(\"/any\", h)\n  .listen(3000)\n.get(variable)")
	want := []DemoRoute{{"GET", "/"}, {"GET", "/hello/:name"}, {"POST", "/echo"}, {"ANY", "/any"}}
	if len(got) != len(want) {
		t.Fatalf("routes %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("route %d = %v, want %v", i, got[i], want[i])
		}
	}

	html, err := RenderDemoForm(Demo{RuntimeName: "Bun", Filename: "server.js", Code: "x", Entrypoint: "bun server.js", Domain: "apps.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Live at", "apps.example.com", "No routes yet", ">JS<", "JavaScript"} {
		if !strings.Contains(html, want) {
			t.Errorf("form is missing %q", want)
		}
	}
	if html, _ := RenderDemoForm(Demo{Filename: "server.ts", Code: "x", Entrypoint: "bun server.ts"}); strings.Contains(html, "Live at") {
		t.Error("address shown without a services domain")
	}
}
