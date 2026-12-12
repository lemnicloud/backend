package platform

import (
	"sort"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// certificateNeed is one certificate an edge should hold.
type certificateNeed struct {
	// The certificate's subject, for example *.acme.apps.example.com.
	subject string
	// Whose key encrypts it: a namespace id, or "platform".
	scope string
	// Issue with DNS-01 through the edge's DNS provider. Otherwise HTTP-01.
	dns bool
	// One certificate for both the S3 endpoint and its wildcard (bucket hosts).
	storage bool
}

// names is what the edge serves the certificate for.
func (n certificateNeed) names() []string {
	if n.storage {
		return []string{n.subject, "*." + n.subject}
	}
	return []string{n.subject}
}

// certificateNeeds lists the certificates an edge should hold, from what exists in its region,
// not from what is running. A namespace gets its services wildcard on the region's services
// domain once it has a web service there, and its S3 certificate (endpoint and bucket
// wildcard) on the region's S3 domain once it has an S3 volume there. Changing a region's
// domains changes every subject, and the next certificate pass issues the new ones.
//
// Platform names are always issued with DNS-01, never HTTP-01: an edge without a DNS
// provider gets none. Active custom domains without an uploaded certificate use HTTP-01.
func certificateNeeds(app core.App, edge *core.Record) ([]certificateNeed, error) {
	region := findRegion(app, edge.GetString("region"))
	if region == nil {
		return nil, nil
	}
	regions, err := loadRegionIndex(app)
	if err != nil {
		return nil, err
	}
	namespaces, err := app.FindAllRecords("namespaces")
	if err != nil {
		return nil, err
	}
	slugs := make(map[string]string, len(namespaces))
	for _, ns := range namespaces {
		slugs[ns.Id] = ns.GetString("slug")
	}
	seen := map[string]bool{}
	var needs []certificateNeed
	add := func(n certificateNeed) {
		if n.subject != "" && !seen[n.subject] {
			seen[n.subject] = true
			needs = append(needs, n)
		}
	}

	allServices, err := app.FindAllRecords("services", dbx.HashExp{"type": "web"})
	if err != nil {
		return nil, err
	}
	services := allServices[:0]
	for _, svc := range allServices {
		if regions.service(svc) == region.Id {
			services = append(services, svc)
		}
	}
	if domain := region.GetString("services_domain"); domain != "" {
		for _, svc := range services {
			ns := svc.GetString("namespace")
			slug := slugs[ns]
			if slug == "" {
				continue
			}
			add(certificateNeed{subject: "*." + slug + "." + domain, scope: ns, dns: true})
		}
	}

	if domain := region.GetString("s3_domain"); domain != "" {
		volumes, err := app.FindRecordsByFilter("volumes", "s3=true && desired_state!='deleted'", "id", 0, 0)
		if err != nil {
			return nil, err
		}
		direct := directS3Namespaces(app)
		for _, v := range volumes {
			ns := v.GetString("namespace")
			slug := slugs[ns]
			if slug == "" || !direct[ns] || regions.pool[v.GetString("pool")] != region.Id {
				continue
			}
			add(certificateNeed{subject: slug + "." + domain, scope: ns, dns: true, storage: true})
		}
	}

	if domain := region.GetString("pages_domain"); domain != "" {
		pages, err := app.FindRecordsByFilter("pages", "region = {:r}", "id", 0, 0, dbx.Params{"r": region.Id})
		if err != nil {
			return nil, err
		}
		for _, page := range pages {
			ns := page.GetString("namespace")
			if slug := slugs[ns]; slug != "" {
				add(certificateNeed{subject: "*." + slug + "." + domain, scope: ns, dns: true})
			}
		}
	}

	domains, err := app.FindAllRecords("domains")
	if err != nil {
		return nil, err
	}
	webServices := make(map[string]*core.Record, len(services))
	for _, svc := range services {
		webServices[svc.Id] = svc
	}
	regionPages, err := app.FindRecordsByFilter("pages", "region = {:r}", "id", 0, 0, dbx.Params{"r": region.Id})
	if err != nil {
		return nil, err
	}
	pagesInRegion := make(map[string]bool, len(regionPages))
	for _, page := range regionPages {
		pagesInRegion[page.Id] = true
	}
	lookup := newDomainLookup(app)
	lookup.domains = domains
	for _, d := range domains {
		svc := webServices[d.GetString("service")]
		if svc == nil && !pagesInRegion[d.GetString("page")] {
			continue
		}
		if d.GetString("certificate_mode") == "uploaded" || !lookup.active(d) {
			continue
		}
		scope := d.GetString("namespace")
		if svc != nil {
			scope = svc.GetString("namespace")
		}
		add(certificateNeed{subject: d.GetString("hostname"), scope: scope})
	}

	sort.Slice(needs, func(i, j int) bool { return needs[i].subject < needs[j].subject })
	return needs, nil
}

// certificateNeedsKey identifies a set of needs, so a pass runs as soon as it changes.
func certificateNeedsKey(edge *core.Record, needs []certificateNeed) string {
	var b strings.Builder
	b.WriteString(edge.Id + "|" + edge.GetString("dns_provider") + "|" + edge.GetString("acme_email"))
	for _, n := range needs {
		b.WriteString("\n" + n.subject + "|" + n.scope)
	}
	return b.String()
}
