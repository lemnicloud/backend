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

// serviceHost is a web service's public hostname: <name>-<namespace slug>.<domain>.
func serviceHost(name, slug, domain string) string {
	return name + "-" + slug + "." + domain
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

// servicesOnLabel finds web services whose public label is label. A label can be
// read more than one way, because both the service name and the slug may contain
// hyphens: my-app in acme, or my in app-acme. skipNamespace is left out of the
// search, which a slug rename needs because the stored slug is still the old one.
func servicesOnLabel(app core.App, label, exceptService, skipNamespace string) ([]*core.Record, error) {
	nss, err := app.FindAllRecords("namespaces")
	if err != nil {
		return nil, err
	}
	var out []*core.Record
	for _, ns := range nss {
		if ns.Id == skipNamespace {
			continue
		}
		slug := ns.GetString("slug")
		name, ok := strings.CutSuffix(label, "-"+slug)
		if !ok || !migrations.SlugRe.MatchString(slug) || !migrations.ServiceNameRe.MatchString(name) {
			continue
		}
		recs, err := app.FindAllRecords("services", dbx.HashExp{"name": name, "namespace": ns.Id, "type": "web"})
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if r.Id != exceptService {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// webServiceByHost is the one web service served at host. Zero or several matches
// both mean there isn't one to route to.
func webServiceByHost(app core.App, host, domain string) (*core.Record, error) {
	label, ok := hostLabel(host, domain)
	if !ok {
		return nil, nil
	}
	found, err := servicesOnLabel(app, label, "", "")
	if err != nil || len(found) != 1 {
		return nil, err
	}
	return found[0], nil
}

func reserved(name string, list []string) bool {
	return slices.Contains(list, name) || strings.HasPrefix(name, "angel")
}

func (p *Platform) bindNames() {
	p.app.OnRecordValidate("users").BindFunc(func(e *core.RecordEvent) error {
		if reserved(e.Record.GetString("handle"), reservedSlugs) {
			return validation.Errors{"handle": validation.NewError("validation_reserved_name", "This name is reserved.")}
		}
		return e.Next()
	})
	p.app.OnRecordValidate("services").BindFunc(func(e *core.RecordEvent) error {
		name := e.Record.GetString("name")
		if reserved(name, reservedServiceNames) {
			return validation.Errors{"name": validation.NewError("validation_reserved_name", "This name is reserved.")}
		}
		if e.Record.GetString("type") != "web" {
			return e.Next()
		}
		ns, err := e.App.FindRecordById("namespaces", e.Record.GetString("namespace"))
		if err != nil {
			return err
		}
		taken, err := servicesOnLabel(e.App, name+"-"+ns.GetString("slug"), e.Record.Id, "")
		if err != nil {
			return err
		}
		if len(taken) > 0 {
			return validation.Errors{"name": validation.NewError("validation_host_taken", "Another service is already served at this address.")}
		}
		return e.Next()
	})
	p.app.OnRecordValidate("namespaces").BindFunc(func(e *core.RecordEvent) error {
		slug := e.Record.GetString("slug")
		// A personal namespace's slug is its user's handle, already checked on the user.
		if e.Record.GetString("kind") == "shared" && reserved(slug, reservedSlugs) {
			return validation.Errors{"slug": validation.NewError("validation_reserved_name", "This name is reserved.")}
		}
		if e.Record.IsNew() || e.Record.Original().GetString("slug") == slug {
			return e.Next()
		}
		svcs, err := e.App.FindAllRecords("services", dbx.HashExp{"namespace": e.Record.Id, "type": "web"})
		if err != nil {
			return err
		}
		for _, svc := range svcs {
			taken, err := servicesOnLabel(e.App, svc.GetString("name")+"-"+slug, svc.Id, e.Record.Id)
			if err != nil {
				return err
			}
			if len(taken) > 0 {
				return validation.Errors{"slug": validation.NewError("validation_host_taken", "Renaming this namespace would give "+svc.GetString("name")+" the same address as another service.")}
			}
		}
		return e.Next()
	})
}
