package platform

import (
	"slices"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"

	"angelcloud/backend/internal/migrations"
)

// Handles and namespace slugs share one name space (a personal namespace's slug is its user's handle).
var reservedSlugs = []string{"system", "admin", "api", "app", "www", "root"}

// Service names are still reserved even though the public hostname also carries
// the namespace slug: the console keeps its own hostname.
var reservedServiceNames = []string{"www", "api", "admin", "app", "status", "console"}

// serviceHost is a web service's public hostname: <name>.<namespace slug>.<domain>.
func serviceHost(name, slug, domain string) string {
	return name + "." + slug + "." + domain
}

// serviceNames splits host into the service name and namespace slug.
// The host is exactly two labels under domain. A one-label name is not a service hostname.
func serviceNames(host, domain string) (name, slug string, ok bool) {
	domain = strings.ToLower(domain)
	rest, found := strings.CutSuffix(strings.ToLower(host), "."+domain)
	if domain == "" || !found {
		return "", "", false
	}
	name, slug, found = strings.Cut(rest, ".")
	if !found || strings.Contains(slug, ".") {
		return "", "", false
	}
	if !migrations.ServiceNameRe.MatchString(name) || !migrations.SlugRe.MatchString(slug) {
		return "", "", false
	}
	return name, slug, true
}

// webServiceByHost is the web service served at host, or nil when there isn't one.
func webServiceByHost(app core.App, host, domain string) (*core.Record, error) {
	name, slug, ok := serviceNames(host, domain)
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
	return slices.Contains(list, name)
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
	// A handle is the personal namespace's slug, and so part of its services' hostnames.
	p.app.OnRecordValidate("users").BindFunc(func(e *core.RecordEvent) error {
		// A record saved again right after its create has no original yet (OAuth2 sign-up does that).
		if orig := e.Record.Original().GetString("handle"); !e.Record.IsNew() && orig != "" && orig != e.Record.GetString("handle") {
			return validation.Errors{"handle": validation.NewError("validation_immutable", "A handle can't change.")}
		}
		return e.Next()
	})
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
