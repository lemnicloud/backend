package platform

import (
	"bytes"
	"encoding/json"
	"html/template"
	"path"
	"regexp"
	"slices"
	"strings"

	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// The landing page's demo (docs/landing-demo.md): a Bun file and its build script in the hero.
// The backend only renders it. Deploy keeps the draft in the visitor's browser and opens the
// console, which fills in the new-service form from it; nothing is stored here.
const (
	demoKeyPrefix     = "services.demo."
	demoFilenameKey   = demoKeyPrefix + "source_filename"
	demoCodeKey       = demoKeyPrefix + "source_code"
	demoBuildKey      = demoKeyPrefix + "build_script"
	demoEntrypointKey = demoKeyPrefix + "entrypoint"

	// The demo always runs on the runtime named bun.
	demoRuntimeName = "bun"

	demoCodeMax    = 512000
	demoBuildMax   = 20000
	demoCommandMax = 200

	demoCacheKey = "platform.landingDemo"
)

// Demo is what the landing page shows and what a draft copies when it's made.
type Demo struct {
	RuntimeID   string `json:"runtime_id"`
	RuntimeName string `json:"runtime_name"`
	Filename    string `json:"source_filename"`
	Code        string `json:"source_code"`
	BuildScript string `json:"build_script"`
	Entrypoint  string `json:"entrypoint"`
	// Domain is services.domain, for the address the demo would get. Empty leaves it out.
	Domain string `json:"domain"`
}

// LoadDemo reads the demo from platform_config. It's shown only when the file name, code and
// start command are set and the bun runtime is enabled and offered by a tier group.
func LoadDemo(app core.App) (Demo, bool) {
	d := Demo{
		Filename:    configString(app, demoFilenameKey),
		Code:        configString(app, demoCodeKey),
		BuildScript: configString(app, demoBuildKey),
		Entrypoint:  configString(app, demoEntrypointKey),
		Domain:      ServicesDomain(app),
	}
	if d.Filename == "" || d.Code == "" || strings.TrimSpace(d.Entrypoint) == "" {
		return d, false
	}
	models, err := ListModels(app)
	if err != nil {
		return d, false
	}
	for _, m := range models {
		i := slices.IndexFunc(m.Runtimes, func(r ModelRuntime) bool { return r.Slug == demoRuntimeName && !r.Application })
		if i >= 0 {
			d.RuntimeID, d.RuntimeName = m.Runtimes[i].ID, m.Runtimes[i].Name
			return d, true
		}
	}
	return d, false
}

// RenderDemo is the landing hero's demo form, or "" when there's no demo. The result is kept
// in the app's store until a record it depends on changes.
func RenderDemo(app core.App) (string, error) {
	if cached, ok := app.Store().GetOk(demoCacheKey); ok {
		if s, ok := cached.(string); ok {
			return s, nil
		}
	}
	html := ""
	if d, ok := LoadDemo(app); ok {
		var err error
		if html, err = RenderDemoForm(d); err != nil {
			return "", err
		}
	}
	app.Store().Set(demoCacheKey, html)
	return html, nil
}

// RenderDemoForm is the demo form for d. The frontend's dev fixture uses it too.
func RenderDemoForm(d Demo) (string, error) {
	language, badge := demoLanguage(d.Filename)
	// The editor shows a line number for every line, the empty one after a last newline too.
	// The server writes the first ones beside the textarea until the editor takes over.
	lines := make([]int, min(strings.Count(d.Code, "\n")+1, 200))
	for i := range lines {
		lines[i] = i + 1
	}
	var buf bytes.Buffer
	view := struct {
		Demo
		Language, Badge string
		Lines           []int
		Routes          []DemoRoute
	}{d, language, badge, lines, DemoRoutes(d.Code)}
	if err := demoTmpl.Execute(&buf, view); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// DemoRoute is a route the demo's code declares, for the editor's Routes panel.
type DemoRoute struct {
	Method string
	Path   string
}

// demoRouteRe finds .get("/path"), .post('/path') and the like. The editor runs the same
// expression as the code changes (src/landing-editor.ts).
var demoRouteRe = regexp.MustCompile("\\.(get|post|put|patch|delete|all)\\(\\s*[\"'`]([^\"'`\\n]{1,80})[\"'`]")

// DemoRoutes lists the first eight routes in code, in order.
func DemoRoutes(code string) []DemoRoute {
	var out []DemoRoute
	for _, m := range demoRouteRe.FindAllStringSubmatch(code, 8) {
		method := strings.ToUpper(m[1])
		if method == "ALL" {
			method = "ANY"
		}
		out = append(out, DemoRoute{Method: method, Path: m[2]})
	}
	return out
}

// demoLanguage names the file's language for the status bar and the tab, from its extension.
// The editor picks its grammar the same way (src/landing-editor.ts).
func demoLanguage(filename string) (name, badge string) {
	switch strings.ToLower(path.Ext(filename)) {
	case ".ts", ".mts", ".cts":
		return "TypeScript", "TS"
	case ".tsx":
		return "TypeScript JSX", "TSX"
	case ".jsx":
		return "JavaScript JSX", "JSX"
	}
	return "JavaScript", "JS"
}

// An editor window in the site's colors: a title bar with Deploy; an explorer with the file
// and what the build adds; the editor with its tab and line numbers; a panel with the routes
// the code declares, the address the app would get, the editable build script and the
// read-only start command; and a status bar. The landing page centers it under the headline on
// wide screens and hides it on narrow ones (theme.css, .hero-grid).
// Class names here are repeated in the frontend's landing.html, so its stylesheet has them,
// and the demo-* ones are styled at the end of its theme.css.
// The textareas have no name: without JavaScript, Deploy only opens the console, and the code
// never ends up in a URL.
// A newline right after <textarea> is dropped by the HTML parser, so code that starts with a
// blank line keeps it.
var demoTmpl = template.Must(template.New("demo").Parse(`<form id="demo" action="/app/" data-runtime="{{.RuntimeID}}" data-filename="{{.Filename}}" data-entrypoint="{{.Entrypoint}}" class="demo-ide relative hidden min-w-0 flex-col border bg-card text-card-foreground shadow-xl lg:flex">
  <div class="flex h-11 items-center gap-4 border-b bg-muted/50 pl-4 pr-2">
    <span class="flex shrink-0 gap-1.5" aria-hidden="true"><span class="demo-dot-pink size-2.5"></span><span class="size-2.5 bg-primary"></span><span class="size-2.5 bg-brand-turquoise"></span></span>
    <span class="min-w-0 flex-1 truncate text-center font-mono text-xs text-muted-foreground">my-app <span class="px-1">/</span> <span class="text-foreground">{{.Filename}}</span></span>
    <button type="submit" class="pixel-corners inline-flex h-8 shrink-0 items-center gap-2 bg-primary px-4 text-sm font-medium text-primary-foreground hover:bg-primary/85"><svg viewBox="0 0 4 7" class="h-3 w-auto" shape-rendering="crispEdges" aria-hidden="true"><path d="M0 0h1v7H0zM1 1h1v5H1zM2 2h1v3H2zM3 3h1v1H3z" fill="currentColor"></path></svg>Deploy</button>
  </div>
  <div class="demo-body grid min-w-0 grid-cols-[13rem_minmax(0,1fr)_18rem]">
    <div class="flex min-w-0 flex-col border-r bg-muted/30 text-xs">
      <p class="demo-heading px-4 pt-3 pb-2">Explorer</p>
      <p class="flex items-center gap-1.5 px-3 py-1 font-mono text-foreground"><svg viewBox="0 0 5 3" class="h-1.5 w-auto text-muted-foreground" shape-rendering="crispEdges" aria-hidden="true"><path d="M0 0h1v1h1v1h1V1h1V0h1v1H4v1H3v1H2V2H1V1H0z" fill="currentColor"></path></svg>my-app</p>
      <p class="relative flex items-center gap-2 bg-primary/10 py-1 pr-3 pl-7 font-mono text-foreground"><span class="absolute inset-y-0 left-0 w-0.5 bg-primary" aria-hidden="true"></span><span class="w-6 text-[10px] font-semibold text-primary" aria-hidden="true">{{.Badge}}</span><span class="truncate">{{.Filename}}</span></p>
      <p class="flex items-center gap-2 py-1 pr-3 pl-7 font-mono text-muted-foreground/70"><span class="w-6 text-[10px] font-semibold" aria-hidden="true">{}</span><span class="truncate">package.json</span><span class="ml-auto font-sans text-[10px]">build</span></p>
      <p class="flex items-center gap-2 py-1 pr-3 pl-7 font-mono text-muted-foreground/70"><svg viewBox="0 0 5 3" class="mx-px h-1.5 w-auto -rotate-90" shape-rendering="crispEdges" aria-hidden="true"><path d="M0 0h1v1h1v1h1V1h1V0h1v1H4v1H3v1H2V2H1V1H0z" fill="currentColor"></path></svg><span class="ml-3 truncate">node_modules</span><span class="ml-auto font-sans text-[10px]">build</span></p>
      <p class="mt-auto border-t px-4 py-3 leading-relaxed text-muted-foreground">Edit the code, then deploy it to your own account.</p>
    </div>
    <div class="flex min-w-0 flex-col">
      <div class="flex h-9 items-stretch border-b bg-muted/30 text-xs">
        <span class="relative flex min-w-0 items-center gap-2 border-r bg-card px-4 font-mono"><span class="brand-gradient absolute inset-x-0 top-0 h-0.5" aria-hidden="true"></span><span class="text-[10px] font-semibold text-primary" aria-hidden="true">{{.Badge}}</span><span class="truncate">{{.Filename}}</span></span>
      </div>
      <div id="demo-editor" class="demo-editor relative min-w-0"><div class="demo-gutter" aria-hidden="true">{{range .Lines}}<span>{{.}}</span>{{end}}</div><textarea id="demo-code" class="demo-code" spellcheck="false" autocapitalize="off" autocomplete="off" autocorrect="off" wrap="off" aria-label="{{.Filename}}" data-filename="{{.Filename}}">
{{.Code}}</textarea></div>
    </div>
    <div class="flex min-w-0 flex-col border-l bg-muted/30 text-xs">
      <p class="demo-heading px-4 pt-3 pb-2">Routes</p>
      <ul id="demo-routes" class="flex min-h-24 flex-col gap-1 px-4 font-mono">{{range .Routes}}<li class="flex min-w-0 gap-3"><span class="demo-method demo-method-{{.Method}} w-12 shrink-0">{{.Method}}</span><span class="truncate text-foreground">{{.Path}}</span></li>{{else}}<li class="text-muted-foreground">No routes yet</li>{{end}}</ul>
      {{- if .Domain}}
      <p class="demo-heading mt-3 border-t px-4 pt-3 pb-2">Live at</p>
      <p class="px-4 font-mono break-all text-foreground">demo.<span class="text-muted-foreground">you</span>.{{.Domain}}</p>
      {{- end}}
      <label for="demo-build" class="demo-heading mt-3 block border-t px-4 pt-3 pb-2">Build</label>
      <div class="mx-4 border bg-background px-2.5 py-2 font-mono leading-relaxed focus-within:border-ring"><textarea id="demo-build" rows="3" class="demo-build block w-full resize-none bg-transparent outline-none" spellcheck="false" autocapitalize="off" autocomplete="off" autocorrect="off">
{{.BuildScript}}</textarea></div>
      <p class="demo-heading mt-3 flex items-center gap-1.5 px-4 pb-2">Start<svg viewBox="0 0 5 6" class="h-2.5 w-auto" shape-rendering="crispEdges" aria-hidden="true"><path d="M1 0h3v1H1zM0 1h1v2H0zM4 1h1v2H4zM0 3h5v3H0z" fill="currentColor"></path></svg></p>
      <p class="mx-4 mb-4 flex cursor-not-allowed items-center gap-2 border border-dashed bg-muted/50 px-2.5 py-2 font-mono text-muted-foreground" title="Change the start command after deploying" aria-readonly="true"><span class="truncate">{{.Entrypoint}}</span><span class="ml-auto shrink-0 font-sans text-[10px]">read-only</span></p>
    </div>
  </div>
  <div class="flex h-7 items-center gap-4 overflow-hidden bg-primary px-4 font-mono text-[11px] text-primary-foreground">
    <span class="shrink-0">{{.RuntimeName}}</span><span id="demo-cursor" class="ml-auto shrink-0">Ln 1, Col 1</span><span class="shrink-0">{{.Language}}</span><span class="shrink-0 opacity-80">UTF-8</span>
  </div>
</form>`))

func (p *Platform) bindDemo() {
	clear := func(e *core.RecordEvent) error {
		e.App.Store().Remove(demoCacheKey)
		return e.Next()
	}
	for _, name := range []string{"platform_config", "runtimes", "tier_groups", "tiers"} {
		p.app.OnRecordAfterCreateSuccess(name).BindFunc(clear)
		p.app.OnRecordAfterUpdateSuccess(name).BindFunc(clear)
		p.app.OnRecordAfterDeleteSuccess(name).BindFunc(clear)
	}
}

// validateDemoConfig checks a services.demo.* value: a JSON string within its limit.
func validateDemoConfig(key, scope, raw string) error {
	if scope != "global" {
		return validation.Errors{"scope": validation.NewError("validation_global", "The landing demo is global.")}
	}
	var s string
	if json.Unmarshal([]byte(raw), &s) != nil {
		return validation.Errors{"value": validation.NewError("validation_string", "Must be a JSON string.")}
	}
	limit := map[string]int{demoFilenameKey: 128, demoCodeKey: demoCodeMax, demoBuildKey: demoBuildMax, demoEntrypointKey: demoCommandMax}[key]
	if limit == 0 {
		return validation.Errors{"key": validation.NewError("validation_key", "Use services.demo.source_filename, source_code, build_script or entrypoint.")}
	}
	if len(s) > limit {
		return validation.Errors{"value": validation.NewError("validation_length", "Too long.")}
	}
	if key == demoFilenameKey && s != "" && !validSourceFilename(s) {
		return validation.Errors{"value": validation.NewError("validation_invalid", "Use a single filename with letters, digits, dots, dashes or underscores.")}
	}
	return nil
}
