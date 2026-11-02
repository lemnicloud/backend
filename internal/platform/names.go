package platform

import (
	"slices"
	"strings"

	"github.com/pocketbase/dbx"
	validation "github.com/pocketbase/ozzo-validation/v4"
	"github.com/pocketbase/pocketbase/core"

	"angelcloud/backend/internal/migrations"
)

// Handles and namespace slugs share one name space (a personal namespace's slug is its user's handle).
var reservedSlugs = []string{"system", "admin", "api", "app", "www", "root"}

// Service names are still reserved even though the public hostname also carries
// the namespace slug: the console keeps its own hostname.
var reservedServiceNames = []string{"www", "api", "admin", "app", "status", "console"}

// serviceHost is a web service's public hostname: <name>--<namespace slug>.<domain>.
// The separator is two hyphens because a slug cannot contain "--", so the split is
// the last "--" even when the service name has hyphens.
func serviceHost(name, slug, domain string) string {
	return name + "--" + slug + "." + domain
}

// hostLabel is the single label under the services domain, or false when host
// is not a service hostname.
func hostLabel(host, domain string) (string, bool) {
	domain = strings.ToLower(domain)
	label, ok := strings.CutSuffix(strings.ToLower(host), "."+domain)
	if domain == "" || !ok || label == "" || strings.Contains(label, ".") {
		return "", false
	}
	return label, true
}

// splitServiceLabel splits <name>--<slug>. The slug is the part after the last
// "--"; a slug is not allowed to contain that sequence.
func splitServiceLabel(label string) (name, slug string, ok bool) {
	i := strings.LastIndex(label, "--")
	if i <= 0 || i+2 >= len(label) {
		return "", "", false
	}
	name, slug = label[:i], label[i+2:]
	if !migrations.ServiceNameRe.MatchString(name) || !migrations.SlugRe.MatchString(slug) {
		return "", "", false
	}
	return name, slug, true
}

// webServiceByHost is the web service served at host, or nil when there isn't one.
func webServiceByHost(app core.App, host, domain string) (*core.Record, error) {
	label, ok := hostLabel(host, domain)
	if !ok {
		return nil, nil
	}
	name, slug, ok := splitServiceLabel(label)
	if !ok {
		return nil, nil
	}
	ns, err := app.FindFirstRecordByData("namespaces", "slug", slug)
	if err != nil {
		return nil, nil
	}
	found, err := app.FindAllRecords("services", dbx.HashExp{"name": name, "namespace": ns.Id, "type": "web"})
	if err != nil || len(found) != 1 {
		return nil, err
	}
	return found[0], nil
}

func reserved(name string, list []string) bool {
	return slices.Contains(list, name) || strings.HasPrefix(name, "angel")
}

func (p *Platform) bindNames() {
	check := func(field string, list []string) func(e *core.RecordEvent) error {
		return func(e *core.RecordEvent) error {
			name := e.Record.GetString(field)
			if reserved(name, list) {
				return validation.Errors{field: validation.NewError("validation_reserved_name", "This name is reserved.")}
			}
			return e.Next()
		}
	}
	p.app.OnRecordValidate("users").BindFunc(check("handle", reservedSlugs))
	p.app.OnRecordValidate("services").BindFunc(func(e *core.RecordEvent) error {
		// The pattern says the same; this says why.
		if n := len(e.Record.GetString("name")); n > 0 && n < 3 {
			return validation.Errors{"name": validation.NewError("validation_short_name", "Use at least 3 characters.")}
		}
		return e.Next()
	})
	p.app.OnRecordValidate("services").BindFunc(check("name", reservedServiceNames))
	p.app.OnRecordValidate("namespaces").BindFunc(func(e *core.RecordEvent) error {
		// A personal namespace's slug is its user's handle, already checked on the user.
		if e.Record.GetString("kind") == "shared" && reserved(e.Record.GetString("slug"), reservedSlugs) {
			return validation.Errors{"slug": validation.NewError("validation_reserved_name", "This name is reserved.")}
		}
		return e.Next()
	})
}
