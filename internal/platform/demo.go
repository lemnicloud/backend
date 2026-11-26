package platform

import (
	"bytes"
	"encoding/json"
	"html/template"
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
	var buf bytes.Buffer
	if err := demoTmpl.Execute(&buf, d); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// Class names here are repeated in the frontend's landing.html, so its stylesheet has them.
// The textareas have no name: without JavaScript, Deploy only opens the console, and the code
// never ends up in a URL.
// A newline right after <textarea> is dropped by the HTML parser, so code that starts with a
// blank line keeps it.
var demoTmpl = template.Must(template.New("demo").Parse(`<form id="demo" action="/app/" data-runtime="{{.RuntimeID}}" data-filename="{{.Filename}}" data-entrypoint="{{.Entrypoint}}" class="demo-card relative flex min-w-0 flex-col border bg-card text-card-foreground shadow-sm">
  <div class="flex items-center justify-between gap-3 border-b px-4 py-2.5 text-xs"><span class="truncate font-mono">{{.Filename}}</span><span class="shrink-0 text-muted-foreground">{{.RuntimeName}}</span></div>
  <div id="demo-editor" class="demo-editor min-w-0"><textarea id="demo-code" class="demo-code" spellcheck="false" autocapitalize="off" autocomplete="off" autocorrect="off" wrap="off" aria-label="{{.Filename}}" data-filename="{{.Filename}}">
{{.Code}}</textarea></div>
  <div class="border-t px-4 py-3"><label for="demo-build" class="text-xs text-muted-foreground">Build script</label><textarea id="demo-build" rows="2" class="demo-build mt-1.5 block w-full resize-none border bg-background px-2.5 py-1.5 font-mono text-xs leading-relaxed outline-none focus-visible:border-ring" spellcheck="false" autocapitalize="off" autocomplete="off" autocorrect="off">
{{.BuildScript}}</textarea></div>
  <div class="flex flex-wrap items-center justify-between gap-3 border-t px-4 py-3"><span class="min-w-0 text-xs text-muted-foreground">Start command <code class="font-mono text-foreground">{{.Entrypoint}}</code></span><button type="submit" class="pixel-corners inline-flex h-9 shrink-0 items-center justify-center bg-primary px-4 text-sm font-medium text-primary-foreground hover:bg-primary/85">Deploy →</button></div>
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
