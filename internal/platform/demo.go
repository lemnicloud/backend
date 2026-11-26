package platform

import (
	"bytes"
	"encoding/json"
	"html/template"
	"path"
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
}

// LoadDemo reads the demo from platform_config. It's shown only when the file name, code and
// start command are set and the bun runtime is enabled and offered by a tier group.
func LoadDemo(app core.App) (Demo, bool) {
	d := Demo{
		Filename:    configString(app, demoFilenameKey),
		Code:        configString(app, demoCodeKey),
		BuildScript: configString(app, demoBuildKey),
		Entrypoint:  configString(app, demoEntrypointKey),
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
	}{d, language, badge, lines}
	if err := demoTmpl.Execute(&buf, view); err != nil {
		return "", err
	}
	return buf.String(), nil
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

// An editor window in the site's colors: a title bar with the Deploy button, the file's tab,
// the code with line numbers, the build script as a terminal prompt, and a status bar.
// Class names here are repeated in the frontend's landing.html, so its stylesheet has them,
// and the demo-* ones are styled at the end of its theme.css.
// The textareas have no name: without JavaScript, Deploy only opens the console, and the code
// never ends up in a URL.
// A newline right after <textarea> is dropped by the HTML parser, so code that starts with a
// blank line keeps it.
var demoTmpl = template.Must(template.New("demo").Parse(`<form id="demo" action="/app/" data-runtime="{{.RuntimeID}}" data-filename="{{.Filename}}" data-entrypoint="{{.Entrypoint}}" class="demo-ide relative flex min-w-0 flex-col border bg-card text-card-foreground shadow-sm">
  <div class="flex h-10 items-center gap-3 border-b bg-muted/50 pl-3 pr-1.5">
    <span class="flex shrink-0 gap-1.5" aria-hidden="true"><span class="demo-dot demo-dot-pink size-2"></span><span class="size-2 bg-primary"></span><span class="size-2 bg-brand-turquoise"></span></span>
    <span class="min-w-0 flex-1 truncate text-center font-mono text-xs text-muted-foreground">my-app</span>
    <button type="submit" class="pixel-corners inline-flex h-7 shrink-0 items-center gap-1.5 bg-primary px-3 text-xs font-medium text-primary-foreground hover:bg-primary/85"><svg viewBox="0 0 4 7" class="h-2.5 w-auto" shape-rendering="crispEdges" aria-hidden="true"><path d="M0 0h1v7H0zM1 1h1v5H1zM2 2h1v3H2zM3 3h1v1H3z" fill="currentColor"></path></svg>Deploy</button>
  </div>
  <div class="flex h-9 items-stretch border-b bg-muted/30 text-xs">
    <span class="relative flex min-w-0 items-center gap-2 border-r bg-card px-3 font-mono"><span class="brand-gradient absolute inset-x-0 top-0 h-0.5" aria-hidden="true"></span><span class="text-[10px] font-semibold text-primary" aria-hidden="true">{{.Badge}}</span><span class="truncate">{{.Filename}}</span></span>
  </div>
  <div id="demo-editor" class="demo-editor relative min-w-0"><div class="demo-gutter" aria-hidden="true">{{range .Lines}}<span>{{.}}</span>{{end}}</div><textarea id="demo-code" class="demo-code" spellcheck="false" autocapitalize="off" autocomplete="off" autocorrect="off" wrap="off" aria-label="{{.Filename}}" data-filename="{{.Filename}}">
{{.Code}}</textarea></div>
  <div class="border-t">
    <div class="flex h-8 items-stretch border-b px-3 font-mono text-[11px] uppercase tracking-wider"><label for="demo-build" class="relative flex items-center text-foreground">Build<span class="absolute inset-x-0 bottom-0 h-px bg-foreground" aria-hidden="true"></span></label></div>
    <div class="flex items-start gap-2 bg-background px-3 py-2 font-mono text-xs leading-relaxed"><span class="select-none text-brand-turquoise" aria-hidden="true">$</span><textarea id="demo-build" rows="2" class="demo-build block min-w-0 flex-1 resize-none bg-transparent outline-none" spellcheck="false" autocapitalize="off" autocomplete="off" autocorrect="off">
{{.BuildScript}}</textarea></div>
  </div>
  <div class="flex h-6 items-center gap-3 overflow-hidden bg-primary px-3 font-mono text-[11px] text-primary-foreground">
    <span class="shrink-0">{{.RuntimeName}}</span><span class="min-w-0 truncate">Start: {{.Entrypoint}}</span><span id="demo-cursor" class="ml-auto shrink-0">Ln 1, Col 1</span><span class="hidden shrink-0 sm:inline">{{.Language}}</span>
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
