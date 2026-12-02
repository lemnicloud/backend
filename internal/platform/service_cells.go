package platform

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// How long a series stays at 0 after its cells are gone. avg_over_time ignores
// gaps, so a series that disappears is still billed at its last value.
const serviceCellZeroFor = time.Hour
const onDemandMinBillWindow = time.Minute

// serviceCellSeries is one angelcloud_service_cells line.
type serviceCellSeries struct {
	namespaceID string
	serviceID   string
	service     string
	tier        string
}

// platformMetrics serves backend metrics. The HTTP port is not open to the
// internet. vmagent on the host scrapes it.
func (p *Platform) platformMetrics(e *core.RequestEvent) error {
	counts, err := serviceCellCounts(e.App)
	if err != nil {
		e.App.Logger().Error("service cell metrics", "error", err)
		return e.InternalServerError("Couldn't read service cells.", nil)
	}
	counts = p.retainServiceCells(counts, time.Now())
	var body bytes.Buffer
	fmt.Fprintf(&body, "# HELP angelcloud_service_cells Allocated cells, by service and tier.\n")
	fmt.Fprintf(&body, "# TYPE angelcloud_service_cells gauge\n")
	keys := slices.Collect(maps.Keys(counts))
	slices.SortFunc(keys, func(a, b serviceCellSeries) int {
		if c := strings.Compare(a.serviceID, b.serviceID); c != 0 {
			return c
		}
		return strings.Compare(a.tier, b.tier)
	})
	for _, k := range keys {
		fmt.Fprintf(&body, "angelcloud_service_cells{namespace_id=%q,service_id=%q,service=%q,tier=%q} %d\n",
			k.namespaceID, k.serviceID, k.service, k.tier, counts[k])
	}
	return e.Blob(http.StatusOK, "text/plain; version=0.0.4; charset=utf-8", body.Bytes())
}

// serviceCellCounts is the running cells of every service, grouped by the tier
// the cell was placed with. Each service's current tier is present even at 0.
func serviceCellCounts(app core.App) (map[serviceCellSeries]int, error) {
	tiers, err := app.FindAllRecords("tiers")
	if err != nil {
		return nil, err
	}
	tierName := map[string]string{}
	for _, t := range tiers {
		tierName[t.Id] = t.GetString("name")
	}
	services, err := app.FindAllRecords("services")
	if err != nil {
		return nil, err
	}
	byID := map[string]*core.Record{}
	counts := map[serviceCellSeries]int{}
	for _, svc := range services {
		byID[svc.Id] = svc
		tier := tierName[svc.GetString("tier")]
		if tier == "" {
			continue
		}
		counts[serviceCellSeries{svc.GetString("namespace"), svc.Id, svc.GetString("name"), tier}] = 0
	}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"desired_state": "running"})
	if err != nil {
		return nil, err
	}
	for _, c := range cells {
		svc := byID[c.GetString("service")]
		tier := tierName[c.GetString("tier")]
		if svc == nil || tier == "" {
			continue
		}
		counts[serviceCellSeries{svc.GetString("namespace"), svc.Id, svc.GetString("name"), tier}]++
	}
	var held []struct {
		Cell      string
		Service   string
		Namespace string
		Name      string
		Tier      string
		TierName  string `db:"tier_name"`
	}
	if err := app.DB().NewQuery("SELECT cell, service, namespace, name, tier, tier_name FROM ondemand_cell_minimums WHERE until_ms > {:now}").Bind(dbx.Params{"now": time.Now().UnixMilli()}).All(&held); err != nil {
		return nil, err
	}
	active := map[string]bool{}
	for _, c := range cells {
		active[c.Id] = true
	}
	for _, h := range held {
		if !active[h.Cell] {
			name, tier := h.Name, h.TierName
			if s := byID[h.Service]; s != nil {
				name = s.GetString("name")
			}
			if t := tierName[h.Tier]; t != "" {
				tier = t
			}
			counts[serviceCellSeries{h.Namespace, h.Service, name, tier}]++
		}
	}
	return counts, nil
}

// retainServiceCells keeps a series that just lost its cells at 0 for serviceCellZeroFor.
func (p *Platform) retainServiceCells(current map[serviceCellSeries]int, now time.Time) map[serviceCellSeries]int {
	p.cellSeriesMu.Lock()
	defer p.cellSeriesMu.Unlock()
	if p.cellSeriesSeen == nil {
		p.cellSeriesSeen = map[serviceCellSeries]time.Time{}
	}
	for k, n := range current {
		if n > 0 {
			p.cellSeriesSeen[k] = now.Add(serviceCellZeroFor)
		}
	}
	out := maps.Clone(current)
	for k, until := range p.cellSeriesSeen {
		if _, ok := current[k]; ok {
			continue
		}
		if now.Before(until) {
			out[k] = 0
		} else {
			delete(p.cellSeriesSeen, k)
		}
	}
	return out
}
