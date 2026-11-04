package platform

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	validation "github.com/pocketbase/ozzo-validation/v4"
	"github.com/pocketbase/pocketbase/core"
)

// Average cells over the past hour, one sample a minute, per service and tier.
// namespace_id limits the series to the namespaces due this minute.
func creditUsageQueryFor(namespaceIDs []string) string {
	return `sum_over_time(angelcloud_service_cells{namespace_id=~"` + strings.Join(namespaceIDs, "|") + `"}[1h:1m]) / scalar(count_over_time(vector(1)[1h:1m]))`
}

// randomCreditMinute is one of 0, 5, 10, ..., 55. A namespace keeps the one it gets.
func randomCreditMinute() (int, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(12))
	if err != nil {
		return 0, err
	}
	return int(n.Int64()) * 5, nil
}

func (p *Platform) bindCredits() {
	// Every five minutes, charge the namespaces whose fixed minute is now.
	// The query looks back one hour from that minute.
	p.app.Cron().MustAdd("chargeCredits", "*/5 * * * *", func() {
		if err := chargeCredits(p.app, time.Now()); err != nil {
			p.app.Logger().Error("charging credits", "error", err)
		}
	})
	// An operator changing the balance stops or resumes cells immediately.
	p.app.OnRecordAfterUpdateSuccess("namespaces").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("kind") == "system" {
			return e.Next()
		}
		credits, was := e.Record.GetFloat("credits"), e.Record.Original().GetFloat("credits")
		if credits == was || (credits >= 0 && was >= 0) {
			return e.Next()
		}
		if err := reconcileNamespace(e.App, e.Record.Id); err != nil {
			e.App.Logger().Error("reconciling an overdrawn namespace", "namespace", e.Record.Id, "error", err)
		}
		return e.Next()
	})
	// An operator sets charge_credits to run this namespace's charge immediately.
	// The save stores it as false again.
	p.app.OnRecordUpdate("namespaces").BindFunc(func(e *core.RecordEvent) error {
		if !e.Record.GetBool("charge_credits") {
			return e.Next()
		}
		e.Record.Set("charge_credits", false)
		if e.Record.GetString("kind") == "system" {
			return e.Next()
		}
		if err := applyNamespaceCharge(e.App, e.Record, time.Now()); err != nil {
			return err
		}
		return e.Next()
	})
}

// chargeCredits subtracts cell-hours for the namespaces due at now's UTC minute,
// priced by each tier's credits_per_hour. A namespace is charged at most once per UTC hour.
// Afterwards, every namespace already below zero has its paid cells stopped.
func chargeCredits(app core.App, now time.Time) error {
	billErr := billDueNamespaces(app, now)
	if err := stopOverdrawnNamespaces(app); err != nil && billErr == nil {
		return err
	}
	return billErr
}

func billDueNamespaces(app core.App, now time.Time) error {
	base := strings.TrimRight(configString(app, "monitoring.datasource_url"), "/")
	if base == "" {
		return nil
	}
	now = now.UTC()
	hour := now.Format("2006-01-02T15")
	due, err := app.FindRecordsByFilter("namespaces",
		"credits_minute = {:m} && kind != 'system' && credits_hour != {:h}",
		"", 0, 0, dbx.Params{"m": now.Minute(), "h": hour})
	if err != nil || len(due) == 0 {
		return err
	}
	ids := make([]string, len(due))
	for i, ns := range due {
		ids[i] = ns.Id
	}
	slices.Sort(ids)
	samples, err := creditSamples(base, now, creditUsageQueryFor(ids))
	if err != nil {
		return err
	}
	tiers, err := app.FindAllRecords("tiers")
	if err != nil {
		return err
	}
	rate := map[string]float64{}
	for _, t := range tiers {
		rate[t.GetString("name")] = t.GetFloat("credits_per_hour")
	}
	usage := map[string]float64{}
	for _, s := range samples {
		if s.cells == 0 || rate[s.tier] == 0 {
			continue
		}
		usage[s.namespaceID] += s.cells * rate[s.tier]
	}
	for _, ns := range due {
		ns.Set("credits", ns.GetFloat("credits")-usage[ns.Id])
		ns.Set("credits_hour", hour)
		if err := app.Save(ns); err != nil {
			return err
		}
	}
	return nil
}

// applyNamespaceCharge subtracts this namespace's past hour from the record.
// It ignores the namespace's minute and whether this UTC hour was already charged.
// The caller saves the record.
func applyNamespaceCharge(app core.App, ns *core.Record, now time.Time) error {
	base := strings.TrimRight(configString(app, "monitoring.datasource_url"), "/")
	if base == "" {
		return fmt.Errorf("monitoring.datasource_url is not set")
	}
	now = now.UTC()
	samples, err := creditSamples(base, now, creditUsageQueryFor([]string{ns.Id}))
	if err != nil {
		return err
	}
	tiers, err := app.FindAllRecords("tiers")
	if err != nil {
		return err
	}
	rate := map[string]float64{}
	for _, t := range tiers {
		rate[t.GetString("name")] = t.GetFloat("credits_per_hour")
	}
	var cost float64
	for _, s := range samples {
		if s.namespaceID != ns.Id || s.cells == 0 || rate[s.tier] == 0 {
			continue
		}
		cost += s.cells * rate[s.tier]
	}
	ns.Set("credits", ns.GetFloat("credits")-cost)
	ns.Set("credits_hour", now.Format("2006-01-02T15"))
	return nil
}

// checkServiceCredits refuses a new service, or a higher tier or cell count, unless the
// balance covers one hour of every service the namespace would then be running.
// A change that lowers this service's hourly price is always allowed. A free tier or
// zero cells adds nothing. A new service that omits the cell count is one cell.
// System namespaces are not billed.
func checkServiceCredits(app core.App, svc *core.Record) error {
	cells := svc.GetInt("cell_count")
	if svc.IsNew() && cells == 0 {
		cells = 1
	}
	if !svc.IsNew() && svc.GetString("tier") == svc.Original().GetString("tier") && svc.GetInt("cell_count") == svc.Original().GetInt("cell_count") {
		return nil
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || ns.GetString("kind") == "system" {
		return nil
	}
	desired := svc.GetString("desired_state")
	if svc.IsNew() && desired == "" {
		desired = "running"
	}
	newCost := serviceHourlyCredits(app, svc.GetString("tier"), cells, desired)
	var oldCost float64
	if !svc.IsNew() {
		orig := svc.Original()
		oldCost = serviceHourlyCredits(app, orig.GetString("tier"), orig.GetInt("cell_count"), orig.GetString("desired_state"))
	}
	if newCost+1e-9 < oldCost || newCost <= 0 {
		return nil
	}
	used, err := namespaceUsage(app, ns.Id, svc.Id, "")
	if err != nil {
		return err
	}
	projected := used.CreditsPerHour + newCost
	if ns.GetFloat("credits")+1e-9 >= projected {
		return nil
	}
	field := "tier"
	if !svc.IsNew() && svc.GetString("tier") == svc.Original().GetString("tier") {
		field = "cell_count"
	}
	return validation.Errors{field: validation.NewError("validation_credits", fmt.Sprintf(
		"Running these services needs %s credits an hour, and the namespace has %s.",
		formatCreditAmount(projected), formatCreditAmount(ns.GetFloat("credits"))))}
}

// serviceHourlyCredits is what one service adds to the namespace's hour. A service that
// is not meant to be running, or a free tier, adds nothing.
func serviceHourlyCredits(app core.App, tierID string, cells int, desired string) float64 {
	if desired != "running" || cells <= 0 || tierID == "" {
		return 0
	}
	tier, err := app.FindRecordById("tiers", tierID)
	if err != nil {
		return 0
	}
	rate := tier.GetFloat("credits_per_hour")
	if rate <= 0 {
		return 0
	}
	return rate * float64(cells)
}

// stopOverdrawnNamespaces stops paid cells in every namespace whose balance is below zero.
// A balance of exactly zero is left running. The saved cell count is not changed.
func stopOverdrawnNamespaces(app core.App) error {
	namespaces, err := app.FindRecordsByFilter("namespaces", "credits < 0 && kind != 'system'", "", 0, 0)
	if err != nil {
		return err
	}
	for _, ns := range namespaces {
		if err := reconcileNamespace(app, ns.Id); err != nil {
			return err
		}
	}
	return nil
}

// reconcileNamespace rolls every service in a namespace to its cell count, which
// reconcileCells drops to zero for a paid tier while the balance is below zero.
func reconcileNamespace(app core.App, namespaceID string) error {
	services, err := app.FindAllRecords("services", dbx.HashExp{"namespace": namespaceID})
	if err != nil {
		return err
	}
	for _, svc := range services {
		if err := reconcileCells(app, svc.Id); err != nil {
			return err
		}
	}
	return nil
}

// formatCreditAmount prints stored credits the way the console does, divided by 10,000.
func formatCreditAmount(stored float64) string {
	s := strconv.FormatFloat(stored/10000, 'f', 4, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "" || s == "-" || s == "-0" {
		return "0"
	}
	return s
}

type creditSample struct {
	namespaceID string
	tier        string
	cells       float64
}

func creditSamples(base string, now time.Time, query string) ([]creditSample, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	endpoint := base + "/api/v1/query?time=" + strconv.FormatInt(now.Unix(), 10) + "&query=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("VictoriaMetrics returned %s", res.Status)
	}
	var parsed struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
			} `json:"result"`
		} `json:"data"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	if parsed.Status != "success" {
		if parsed.Error == "" {
			parsed.Error = parsed.Status
		}
		return nil, fmt.Errorf("VictoriaMetrics query failed: %s", parsed.Error)
	}
	var out []creditSample
	for _, row := range parsed.Data.Result {
		if len(row.Value) < 2 {
			continue
		}
		cells, err := strconv.ParseFloat(fmt.Sprint(row.Value[1]), 64)
		if err != nil {
			continue
		}
		out = append(out, creditSample{
			namespaceID: row.Metric["namespace_id"],
			tier:        row.Metric["tier"],
			cells:       cells,
		})
	}
	return out, nil
}
