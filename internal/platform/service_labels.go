package platform

import (
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// bindServiceLabels adds the runtime and tier names beside their record IDs in every
// service the API returns, so clients needn't look the names up, and a web service's
// public platform URL.
func (p *Platform) bindServiceLabels() {
	p.app.OnRecordEnrich("services").BindFunc(func(e *core.RecordEnrichEvent) error {
		e.Record.WithCustomData(true)
		if !realtimeWantsServiceLabels(e) {
			return e.Next()
		}
		e.Record.SetRaw("runtime_name", relationName(e.App, "runtimes", e.Record.GetString("runtime")))
		e.Record.SetRaw("tier_name", relationName(e.App, "tiers", e.Record.GetString("tier")))
		e.Record.SetRaw("url", serviceURL(e.App, e.Record))
		region := findRegion(e.App, serviceRegionID(e.App, e.Record))
		e.Record.SetRaw("region_name", recordString(region, "name"))
		return e.Next()
	})
	// A network and a volume carry their region's name; a volume also its region's S3 domain,
	// for its endpoint.
	p.app.OnRecordEnrich("networks").BindFunc(func(e *core.RecordEnrichEvent) error {
		e.Record.WithCustomData(true)
		e.Record.SetRaw("region_name", recordString(findRegion(e.App, e.Record.GetString("region")), "name"))
		return e.Next()
	})
	p.app.OnRecordEnrich("volumes").BindFunc(func(e *core.RecordEnrichEvent) error {
		e.Record.WithCustomData(true)
		region := findRegion(e.App, volumeRegionID(e.App, e.Record))
		e.Record.SetRaw("region", recordString(region, "id"))
		e.Record.SetRaw("region_name", recordString(region, "name"))
		e.Record.SetRaw("s3_domain", recordString(region, "s3_domain"))
		return e.Next()
	})
}

// serviceURL is a web service's public platform URL, or "" for other services and when its
// region has no services domain.
func serviceURL(app core.App, svc *core.Record) string {
	if svc.GetString("type") != "web" {
		return ""
	}
	if host := serviceHostOf(app, svc); host != "" {
		return "https://" + host
	}
	return ""
}

// serviceHostOf is a service's platform hostname in its region's services domain, or "" when
// the region or the namespace is missing.
func serviceHostOf(app core.App, svc *core.Record) string {
	domain := serviceDomain(app, svc)
	if domain == "" {
		return ""
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		return ""
	}
	return serviceHost(svc.GetString("name"), ns.GetString("slug"), domain)
}

func recordString(r *core.Record, field string) string {
	if r == nil {
		return ""
	}
	return r.GetString(field)
}

// realtimeWantsServiceLabels skips the relation and domain lookups when a realtime
// subscription asks only for the fields its matcher needs.
func realtimeWantsServiceLabels(e *core.RecordEnrichEvent) bool {
	if e.RequestInfo == nil || e.RequestInfo.Context != core.RequestInfoContextRealtime {
		return true
	}
	fields := e.RequestInfo.Query["fields"]
	if fields == "" {
		return true
	}
	for _, field := range strings.Split(fields, ",") {
		switch strings.TrimSpace(field) {
		case "*", "url", "runtime_name", "tier_name", "region_name":
			return true
		}
	}
	return false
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
