package platform

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"angelcloud/backend/api"
	"angelcloud/backend/internal/migrations"

	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// A service template creates several services on one private network and connects them. It is
// data: the console runs it with the user's own session, and the backend only stores it. The
// console makes the same checks (templateProblems in src/lib/service-templates.ts);
// testdata/service_templates.json holds the cases both must agree on.

type serviceTemplate struct {
	Format       int                                `json:"format"`
	Name         string                             `json:"name"`
	Title        string                             `json:"title"`
	Description  string                             `json:"description"`
	Inputs       map[string]*api.RPCField           `json:"inputs"`
	InputOrder   []string                           `json:"input_order"`
	Generate     map[string]serviceTemplateSecret   `json:"generate"`
	Services     map[string]*serviceTemplateService `json:"services"`
	ServiceOrder []string                           `json:"service_order"`
	Steps        []serviceTemplateStep              `json:"steps"`
	Open         *serviceTemplateOpen               `json:"open"`
}

type serviceTemplateSecret struct {
	Length int `json:"length"`
}

type serviceTemplateService struct {
	Runtime             string                        `json:"runtime"`
	Label               string                        `json:"label"`
	Suffix              string                        `json:"suffix"`
	Volume              bool                          `json:"volume"`
	VolumeMB            *int                          `json:"volume_mb"`
	MinMemoryMB         *int                          `json:"min_memory_mb"`
	RecommendedCPU      *float64                      `json:"recommended_cpu"`
	RecommendedMemoryMB *int                          `json:"recommended_memory_mb"`
	Env                 map[string]serviceTemplateEnv `json:"env"`
}

type serviceTemplateEnv struct {
	Value  string `json:"value"`
	Secret bool   `json:"secret"`
}

// serviceTemplateStep either deploys a service or runs one of its operations.
type serviceTemplateStep struct {
	Deploy   string                   `json:"deploy"`
	Run      string                   `json:"run"`
	On       string                   `json:"on"`
	Table    string                   `json:"table"`
	Label    string                   `json:"label"`
	Values   map[string]any           `json:"values"`
	IfExists *serviceTemplateIfExists `json:"if_exists"`
}

type serviceTemplateIfExists struct {
	Match  map[string]string `json:"match"`
	Run    string            `json:"run"`
	Values map[string]any    `json:"values"`
}

type serviceTemplateOpen struct {
	Service string `json:"service"`
	Path    string `json:"path"`
	Label   string `json:"label"`
}

var (
	// Keys appear inside placeholders, where a dot separates the parts.
	templateKeyPattern         = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	templateEnvPattern         = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	templateOpenPattern        = regexp.MustCompile(`^/([^/\\\s][^\\\s]*)?$`)
	templatePlaceholderPattern = regexp.MustCompile(`\$\{([^}]*)\}`)
	templateInputTypes         = []string{"text", "textarea", "email", "url", "password", "password_random"}
	templateServiceFields      = []string{"host", "port", "endpoint", "url"}
)

func (p *Platform) bindServiceTemplates() {
	p.app.OnRecordValidate("service_templates").BindFunc(func(e *core.RecordEvent) error {
		r := e.Record
		// An operator can always switch off or reorder a template that was saved under older rules.
		if old := r.Original(); !r.IsNew() && old.GetString("name") == r.GetString("name") &&
			old.GetString("definition") == r.GetString("definition") && (!r.GetBool("enabled") || old.GetBool("enabled")) {
			return e.Next()
		}
		if err := validateServiceTemplate(r.GetString("name"), []byte(r.GetString("definition"))); err != nil {
			return validation.Errors{"definition": validation.NewError("validation_invalid", err.Error())}
		}
		return e.Next()
	})
}

// serviceTemplates lists the definitions of the enabled templates, in display order.
func (p *Platform) serviceTemplates(e *core.RequestEvent) error {
	records, err := e.App.FindRecordsByFilter("service_templates", "enabled = true", "sort_order,name", 0, 0)
	if err != nil {
		return err
	}
	items := make([]json.RawMessage, 0, len(records))
	for _, r := range records {
		items = append(items, json.RawMessage(r.GetString("definition")))
	}
	return e.JSON(200, map[string]any{"items": items})
}

// validateServiceTemplate reports the first thing wrong with a definition that can be seen
// without its runtimes.
func validateServiceTemplate(name string, raw []byte) error {
	var t *serviceTemplate
	if err := api.DecodeRPC(raw, &t); err != nil {
		return fmt.Errorf("The definition can't be read: %w.", err)
	}
	if t == nil {
		return fmt.Errorf("The definition is empty.")
	}
	if t.Name != name {
		return fmt.Errorf("The definition is named %q. It must match the record's name.", t.Name)
	}
	if problems := t.problems(); len(problems) != 0 {
		return fmt.Errorf("%s", problems[0])
	}
	return nil
}

// placeholders lists a value's placeholders. Only strings have any.
func templatePlaceholders(value any) []string {
	s, _ := value.(string)
	var out []string
	for _, match := range templatePlaceholderPattern.FindAllStringSubmatch(s, -1) {
		out = append(out, match[1])
	}
	return out
}

func (t *serviceTemplate) knownPlaceholder(path string) bool {
	parts := strings.Split(path, ".")
	switch {
	case len(parts) == 3 && parts[0] == "services":
		return t.Services[parts[1]] != nil && slices.Contains(templateServiceFields, parts[2])
	case len(parts) == 2 && parts[0] == "inputs":
		return t.Inputs[parts[1]] != nil
	case len(parts) == 2 && parts[0] == "generate":
		_, ok := t.Generate[parts[1]]
		return ok
	}
	return false
}

// secret reports whether a value carries a generated password or one the user chose.
func (t *serviceTemplate) secret(value any) bool {
	return slices.ContainsFunc(templatePlaceholders(value), func(path string) bool {
		scope, key, _ := strings.Cut(path, ".")
		return scope == "generate" || scope == "inputs" && t.Inputs[key].IsPassword()
	})
}

// completeOrder reports whether an order, when given, lists every key once.
func completeOrder[V any](order []string, items map[string]V) bool {
	if len(order) == 0 {
		return true
	}
	return slices.Equal(slices.Sorted(slices.Values(order)), slices.Sorted(maps.Keys(items)))
}

func (t *serviceTemplate) problems() []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	known := func(where string, value any) {
		for _, path := range templatePlaceholders(value) {
			if !t.knownPlaceholder(path) {
				add("%s uses an unknown placeholder, %s.", where, path)
			}
		}
	}
	noSecret := func(where string, value any) {
		known(where, value)
		if t.secret(value) {
			add("%s would reveal a password.", where)
		}
	}

	if t.Format != 1 {
		add("Unknown format.")
	}
	if t.Name == "" || t.Title == "" || t.Description == "" {
		add("A template needs a name, title and description.")
	}
	if len(t.Services) < 2 {
		add("A template needs two or more services.")
	}
	if t.Inputs == nil {
		add("A template needs inputs, which can be empty.")
	}
	for _, key := range slices.Sorted(maps.Keys(t.Inputs)) {
		field := t.Inputs[key]
		if !templateKeyPattern.MatchString(key) {
			add("%s isn't a valid key.", key)
		}
		if field == nil || !slices.Contains(templateInputTypes, field.Type) {
			add("Input %s has an unsupported type.", key)
			continue
		}
		// The same rules as a runtime's own operation fields.
		form := &api.RPCDescriptor{Protocol: 1, Operations: map[string]*api.RPCOperation{"input": {Title: "Input", Fields: map[string]*api.RPCField{key: field}}}}
		if err := form.Validate(); err != nil {
			add("Input %s isn't a valid field: %s.", key, err)
		}
	}
	if !completeOrder(t.InputOrder, t.Inputs) {
		add("input_order must list every input once.")
	}
	if !completeOrder(t.ServiceOrder, t.Services) {
		add("service_order must list every service once.")
	}
	for _, key := range slices.Sorted(maps.Keys(t.Generate)) {
		if !templateKeyPattern.MatchString(key) {
			add("%s isn't a valid key.", key)
		}
		if length := t.Generate[key].Length; length < 16 || length > 128 {
			add("%s needs a length from 16 to 128.", key)
		}
	}

	suffixes := map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(t.Services)) {
		service := t.Services[key]
		if !templateKeyPattern.MatchString(key) {
			add("%s isn't a valid key.", key)
		}
		if service == nil || !migrations.DNSLabelRe.MatchString(service.Runtime) {
			add("%s needs a runtime.", key)
			continue
		}
		if service.Suffix != "" && !migrations.DNSLabelRe.MatchString(service.Suffix) {
			add("%s has an invalid suffix.", key)
		}
		if suffixes[service.Suffix] {
			add("Two services would get the same name.")
		}
		suffixes[service.Suffix] = true
		for _, size := range []*int{service.MinMemoryMB, service.RecommendedMemoryMB, service.VolumeMB} {
			if size != nil && *size < 1 {
				add("%s needs sizes in whole MB.", key)
			}
		}
		if service.RecommendedCPU != nil && *service.RecommendedCPU <= 0 {
			add("%s needs a recommended CPU above 0.", key)
		}
		for _, name := range slices.Sorted(maps.Keys(service.Env)) {
			variable := service.Env[name]
			if !templateEnvPattern.MatchString(name) {
				add("%s has an invalid variable name, %s.", key, name)
			}
			if variable.Secret {
				known(key+"."+name, variable.Value)
			} else {
				noSecret(key+"."+name, variable.Value)
			}
		}
	}

	deployed := map[string]bool{}
	for _, step := range t.Steps {
		if (step.Deploy == "") == (step.Run == "") {
			add("A step must either deploy or run.")
			continue
		}
		if step.Deploy != "" {
			if t.Services[step.Deploy] == nil {
				add("A step deploys an unknown service, %s.", step.Deploy)
			}
			if deployed[step.Deploy] {
				add("%s is deployed twice.", step.Deploy)
			}
			deployed[step.Deploy] = true
			continue
		}
		if !deployed[step.On] {
			add("%s runs before %s is deployed.", step.Run, step.On)
		}
		if step.Label == "" {
			add("%s needs a label.", step.Run)
		}
		noSecret(step.Run+"'s label", step.Label)
		if step.Values == nil || step.IfExists != nil && step.IfExists.Values == nil {
			add("%s needs values, which can be empty.", step.Run)
		}
		for _, key := range slices.Sorted(maps.Keys(step.Values)) {
			known(step.Run, step.Values[key])
		}
		if step.IfExists == nil {
			continue
		}
		if step.Table == "" {
			add("%s needs a table to use if_exists.", step.Run)
		}
		if step.IfExists.Run == "" {
			add("%s needs something to run in if_exists.", step.Run)
		}
		if len(step.IfExists.Match) == 0 {
			add("%s needs something to match.", step.Run)
		}
		for _, key := range slices.Sorted(maps.Keys(step.IfExists.Values)) {
			known(step.Run, step.IfExists.Values[key])
		}
		for _, key := range slices.Sorted(maps.Keys(step.IfExists.Match)) {
			noSecret(step.Run+"'s match", step.IfExists.Match[key])
		}
	}
	for _, key := range slices.Sorted(maps.Keys(t.Services)) {
		if !deployed[key] {
			add("%s is never deployed.", key)
		}
	}
	if t.Open != nil {
		if t.Services[t.Open.Service] == nil {
			add("open names an unknown service.")
		}
		if !templateOpenPattern.MatchString(t.Open.Path) {
			add("open needs a path on the service.")
		}
		if t.Open.Label == "" {
			add("open needs a label.")
		}
		noSecret("open", t.Open.Path+t.Open.Label)
	}
	return problems
}
