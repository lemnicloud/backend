package platform

import (
	"net"
	"regexp"
	"sort"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// hostnameRe is a lowercase DNS name, such as edge1.internal.
var hostnameRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// regionDomainFields are a region's hostname domains. No two may nest (see nested).
var regionDomainFields = []string{"services_domain", "s3_domain", "pages_domain"}

// Regions (docs/regions.md): a region has runner pools, edges and networks, and its own service
// and S3 domains. A service is in its tier's region (tier → group → pool → region), a volume in
// its pool's, a runner in its pool's.

func (p *Platform) bindRegions() {
	p.app.OnRecordValidate("regions").BindFunc(func(e *core.RecordEvent) error {
		r := e.Record
		if orig := r.Original(); orig != nil && !r.IsNew() && orig.GetString("name") != r.GetString("name") {
			return validation.Errors{"name": validation.NewError("validation_fixed", "A region's name can't change.")}
		}
		// A domain is one region's only, and no region domain may sit inside another: kproxy
		// picks a handler by domain suffix, so a nested domain would send hosts to the wrong
		// one. Only a domain that changed is checked, so existing data that nests for services
		// and S3 stays editable.
		changed := func(field string) bool {
			return r.IsNew() || r.GetString(field) != r.Original().GetString(field)
		}
		conflict := func(field, domain string) error {
			for _, own := range regionDomainFields {
				if own != field {
					if d := r.GetString(own); d != "" && nested(domain, d) {
						return validation.Errors{field: validation.NewError("validation_domain", "This domain overlaps "+d+". Use a domain that isn't inside another region domain.")}
					}
				}
			}
			others, err := e.App.FindAllRecords("regions")
			if err != nil {
				return err
			}
			for _, other := range others {
				if other.Id == r.Id {
					continue
				}
				for _, otherField := range regionDomainFields {
					if d := other.GetString(otherField); d != "" && nested(domain, d) {
						return validation.Errors{field: validation.NewError("validation_domain", "This domain overlaps "+d+". Use a domain that isn't inside another region domain.")}
					}
				}
			}
			return nil
		}
		for _, field := range regionDomainFields {
			domain := r.GetString(field)
			if domain == "" || !changed(field) {
				continue
			}
			if err := conflict(field, domain); err != nil {
				return err
			}
		}
		return e.Next()
	})
	// A network made before regions takes the region of the first service saved in it.
	fill := func(e *core.RecordEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		id := e.Record.GetString("network")
		if id == "" {
			return nil
		}
		network, err := e.App.FindRecordById("networks", id)
		if err != nil || network.GetString("region") != "" {
			return nil
		}
		region := serviceRegionID(e.App, e.Record)
		if region == "" {
			return nil
		}
		network.Set("region", region)
		return e.App.Save(network)
	}
	p.app.OnRecordAfterCreateSuccess("services").BindFunc(fill)
	p.app.OnRecordAfterUpdateSuccess("services").BindFunc(fill)
	// Names are unique per region, so each region can have its own x and x1.
	p.app.OnRecordValidate("tier_groups").BindFunc(func(e *core.RecordEvent) error {
		region := poolRegionID(e.App, e.Record.GetString("pool"))
		groups, err := e.App.FindRecordsByFilter("tier_groups", "id != {:id} && name = {:n}", "", 0, 0, dbx.Params{"id": e.Record.Id, "n": e.Record.GetString("name")})
		if err != nil {
			return err
		}
		for _, g := range groups {
			if poolRegionID(e.App, g.GetString("pool")) == region {
				return validation.Errors{"name": validation.NewError("validation_not_unique", "Another tier group in this region has this name.")}
			}
		}
		return e.Next()
	})
	p.app.OnRecordValidate("tiers").BindFunc(func(e *core.RecordEvent) error {
		region := groupRegionID(e.App, e.Record.GetString("group"))
		tiers, err := e.App.FindRecordsByFilter("tiers", "id != {:id} && name = {:n}", "", 0, 0, dbx.Params{"id": e.Record.Id, "n": e.Record.GetString("name")})
		if err != nil {
			return err
		}
		for _, t := range tiers {
			if groupRegionID(e.App, t.GetString("group")) == region {
				return validation.Errors{"name": validation.NewError("validation_not_unique", "Another tier in this region has this name.")}
			}
		}
		return e.Next()
	})
}

func poolRegionID(app core.App, poolID string) string {
	if poolID == "" {
		return ""
	}
	pool, err := app.FindRecordById("runner_pools", poolID)
	if err != nil {
		return ""
	}
	return pool.GetString("region")
}

func groupRegionID(app core.App, groupID string) string {
	if groupID == "" {
		return ""
	}
	group, err := app.FindRecordById("tier_groups", groupID)
	if err != nil {
		return ""
	}
	return poolRegionID(app, group.GetString("pool"))
}

// tierRegionID is the region a tier runs in, or "" when its pool has none.
func tierRegionID(app core.App, tierID string) string {
	if tierID == "" {
		return ""
	}
	tier, err := app.FindRecordById("tiers", tierID)
	if err != nil {
		return ""
	}
	return groupRegionID(app, tier.GetString("group"))
}

func serviceRegionID(app core.App, svc *core.Record) string {
	return tierRegionID(app, svc.GetString("tier"))
}

func volumeRegionID(app core.App, vol *core.Record) string {
	return poolRegionID(app, vol.GetString("pool"))
}

func runnerRegionID(app core.App, runner *core.Record) string {
	return poolRegionID(app, runner.GetString("pool"))
}

func findRegion(app core.App, id string) *core.Record {
	if id == "" {
		return nil
	}
	r, err := app.FindRecordById("regions", id)
	if err != nil {
		return nil
	}
	return r
}

// serviceDomain is the service domain of a service's region, or "" when it has none.
func serviceDomain(app core.App, svc *core.Record) string {
	if r := findRegion(app, serviceRegionID(app, svc)); r != nil {
		return r.GetString("services_domain")
	}
	return ""
}

// storageDomain is a region's S3 domain, or "" when it has none.
func storageDomain(app core.App, regionID string) string {
	if r := findRegion(app, regionID); r != nil {
		return r.GetString("s3_domain")
	}
	return ""
}

// pagesDomain is a region's Pages domain, or "" when Pages is off there.
func pagesDomain(app core.App, regionID string) string {
	if r := findRegion(app, regionID); r != nil {
		return r.GetString("pages_domain")
	}
	return ""
}

// nested reports whether a equals b or one is a subdomain of the other.
func nested(a, b string) bool {
	return a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a)
}

// regionDomains lists every region's service, S3 and Pages domains: hosts no custom domain
// may use.
func regionDomains(app core.App) []string {
	regions, err := app.FindAllRecords("regions")
	if err != nil {
		return nil
	}
	var out []string
	for _, r := range regions {
		for _, field := range regionDomainFields {
			if d := r.GetString(field); d != "" {
				out = append(out, d)
			}
		}
	}
	sort.Strings(out)
	return out
}

// regionIndex maps tiers, pools and runners to their regions in one pass, for code that
// walks every service or volume (an edge's snapshot).
type regionIndex struct {
	tier   map[string]string
	pool   map[string]string
	runner map[string]string
}

func loadRegionIndex(app core.App) (*regionIndex, error) {
	x := &regionIndex{tier: map[string]string{}, pool: map[string]string{}, runner: map[string]string{}}
	pools, err := app.FindAllRecords("runner_pools")
	if err != nil {
		return nil, err
	}
	for _, p := range pools {
		x.pool[p.Id] = p.GetString("region")
	}
	groups, err := app.FindAllRecords("tier_groups")
	if err != nil {
		return nil, err
	}
	groupRegion := map[string]string{}
	for _, g := range groups {
		groupRegion[g.Id] = x.pool[g.GetString("pool")]
	}
	tiers, err := app.FindAllRecords("tiers")
	if err != nil {
		return nil, err
	}
	for _, t := range tiers {
		x.tier[t.Id] = groupRegion[t.GetString("group")]
	}
	runners, err := app.FindAllRecords("runners")
	if err != nil {
		return nil, err
	}
	for _, r := range runners {
		x.runner[r.Id] = x.pool[r.GetString("pool")]
	}
	return x, nil
}

func (x *regionIndex) service(svc *core.Record) string { return x.tier[svc.GetString("tier")] }

// edgeDialAddress is where the backend reaches the HTTPS listener of a region's edge, to probe
// a service or a custom domain as a visitor would: the private address of an edge in that
// region, or this host when none has one (an edge on the backend's own host).
func edgeDialAddress(app core.App, regionID string) string {
	if regionID != "" {
		edges, err := app.FindRecordsByFilter("edges", "region = {:r} && private_address != ''", "name", 1, 0, dbx.Params{"r": regionID})
		if err == nil && len(edges) > 0 {
			return net.JoinHostPort(edges[0].GetString("private_address"), "443")
		}
	}
	return "127.0.0.1:443"
}

// RegionInfo is a region as users see it.
type RegionInfo struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	DisplayName    string `json:"display_name"`
	Country        string `json:"country"`
	ServicesDomain string `json:"services_domain"`
	S3Domain       string `json:"s3_domain,omitempty"`
	// PagesDomain is where page hostnames live, or "" when Pages is off in this region.
	PagesDomain string `json:"pages_domain,omitempty"`
	// OnDemand reports whether On-demand services can sleep and wake in this region.
	OnDemand bool `json:"ondemand_available"`
}

func regionInfo(app core.App, r *core.Record) RegionInfo {
	return RegionInfo{ID: r.Id, Name: r.GetString("name"), DisplayName: r.GetString("display_name"), Country: r.GetString("country"),
		ServicesDomain: r.GetString("services_domain"), S3Domain: r.GetString("s3_domain"), PagesDomain: r.GetString("pages_domain"), OnDemand: regionOnDemand(app, r.Id)}
}

// ListRegions lists the enabled regions in order, with whether any tier is on offer there.
func ListRegions(app core.App) ([]RegionInfo, error) {
	regions, err := app.FindRecordsByFilter("regions", "enabled = true", "sort_order,name", 0, 0)
	if err != nil {
		return nil, err
	}
	out := make([]RegionInfo, 0, len(regions))
	for _, r := range regions {
		out = append(out, regionInfo(app, r))
	}
	return out, nil
}

// regions lists the enabled regions that have tiers on offer.
func (p *Platform) regions(e *core.RequestEvent) error {
	models, err := ListModels(e.App)
	if err != nil {
		return err
	}
	offered := map[string]bool{}
	for _, m := range models {
		offered[m.Region.ID] = true
	}
	all, err := ListRegions(e.App)
	if err != nil {
		return err
	}
	out := []RegionInfo{}
	for _, r := range all {
		if offered[r.ID] {
			out = append(out, r)
		}
	}
	return e.JSON(200, map[string]any{"items": out})
}

// regionOnDemand reports whether On-demand services can sleep and wake in a region: exactly
// one edge serves it, and that edge can wake services.
func regionOnDemand(app core.App, regionID string) bool {
	if regionID == "" {
		return false
	}
	available, err := trafficAvailability(app, regionID)
	return err == nil && available["ondemand_wake"]
}

// DefaultServicesDomain is the services domain of the first enabled region, for pages that show
// an example address (the landing page and its demo), or "" with no region.
func DefaultServicesDomain(app core.App) string {
	regions, err := app.FindRecordsByFilter("regions", "enabled = true", "sort_order,name", 1, 0)
	if err != nil || len(regions) == 0 {
		return ""
	}
	return regions[0].GetString("services_domain")
}

// anyStorageDomain reports whether any region has an S3 domain.
func anyStorageDomain(app core.App) bool {
	n, err := app.CountRecords("regions", dbx.NewExp("s3_domain != ''"))
	return err == nil && n > 0
}
