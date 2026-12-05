package platform

import "ganigeorgiev.com/pocketbase/pocketbase/core"

// bindServiceLabels adds the runtime and tier names beside their record IDs in every
// service the API returns, so clients needn't look the names up, and a web service's
// public platform URL.
func (p *Platform) bindServiceLabels() {
	p.app.OnRecordEnrich("services").BindFunc(func(e *core.RecordEnrichEvent) error {
		e.Record.WithCustomData(true)
		e.Record.SetRaw("runtime_name", relationName(e.App, "runtimes", e.Record.GetString("runtime")))
		e.Record.SetRaw("tier_name", relationName(e.App, "tiers", e.Record.GetString("tier")))
		e.Record.SetRaw("url", serviceURL(e.App, e.Record))
		return e.Next()
	})
}

// serviceURL is a web service's public platform URL, or "" for other services and when the
// platform has no services domain.
func serviceURL(app core.App, svc *core.Record) string {
	domain := ServicesDomain(app)
	if svc.GetString("type") != "web" || domain == "" {
		return ""
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		return ""
	}
	return "https://" + serviceHost(svc.GetString("name"), ns.GetString("slug"), domain)
}

func relationName(app core.App, collection, id string) string {
	if id == "" {
		return ""
	}
	r, err := app.FindRecordById(collection, id)
	if err != nil {
		return ""
	}
	return r.GetString("name")
}
