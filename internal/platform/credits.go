package platform

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Storage prices: one MB for an hour, in billionths of a dollar. An MB is 1024^2 bytes. A
// fraction of an MB rounds up, so 200 KB is 1 MB. 0, or an unset key, means that storage is free.
// Disk is repositories and volumes with S3 off. S3 is volumes with S3 on, private or public.
const (
	storageDiskPriceKey = "storage.disk_per_mb_hour"
	storageS3PriceKey   = "storage.s3_per_mb_hour"
	// One MB of uncompressed file data a volume export archives, in billionths of a dollar.
	storageExportPriceKey = "storage.export_per_mb"
)

// storagePrice is a storage price key's value, or 0 when it is unset or not a positive number.
func storagePrice(app core.App, key string) float64 {
	v, ok := configNumber(app, key)
	if !ok || v <= 0 {
		return 0
	}
	return v
}

// StoragePrices are the disk and S3 prices per MB-hour.
func StoragePrices(app core.App) (disk, s3 float64) {
	return storagePrice(app, storageDiskPriceKey), storagePrice(app, storageS3PriceKey)
}

// ExportPrice is the price per MB of file data a volume export archives. 0 is free.
func ExportPrice(app core.App) float64 {
	return storagePrice(app, storageExportPriceKey)
}

// exportRunCredits is what one export of this many archived bytes costs, rounded up to the next MB.
func exportRunCredits(bytes int64, price float64) float64 {
	return storageCost(float64(bytes), price)
}

const mebibyte = 1024 * 1024

// Average cells over the past hour, one sample a minute, per service and tier.
// namespace_id limits the series to the namespaces due this minute.
// The divisor is every minute in the hour, so a series that appears halfway through is not a full hour.
func creditUsageQueryFor(namespaceIDs []string) string {
	return `sum_over_time(angelcloud_service_cells{namespace_id=~"` + strings.Join(namespaceIDs, "|") + `"}[1h:1m]) / scalar(count_over_time(vector(1)[1h:1m]))`
}

// storageUsageQuery is the average bytes of one gauge over the past hour, per namespace.
// Minutes with no sample add nothing and the divisor stays the full hour, so they count as zero.
// selector narrows it further, for example to one storage type.
func storageUsageQuery(metric, selector string, namespaceIDs []string) string {
	match := `{namespace_id=~"` + strings.Join(namespaceIDs, "|") + `"` + selector + `}`
	return `sum by (namespace_id) (sum_over_time(` + metric + match + `[1h:1m])) / scalar(count_over_time(vector(1)[1h:1m]))`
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
	p.app.Cron().MustAdd("resetMonthlyAllowances", "0 0 1 * *", func() {
		if err := resetMonthlyAllowances(p.app); err != nil {
			p.app.Logger().Error("resetting monthly allowances", "error", err)
		}
	})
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
		credits, was := availableCredits(e.Record), availableCredits(e.Record.Original())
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
		now := time.Now().UTC()
		app := e.App
		cost, err := namespaceChargeCost(app, e.Record.Id, now)
		if err != nil {
			return err
		}
		return app.RunInTransaction(func(tx core.App) error {
			fresh, err := tx.FindRecordById("namespaces", e.Record.Id)
			if err != nil {
				return err
			}
			orig := e.Record.Original()
			for _, field := range []string{"credits", "allowance_credit", "credits_hour"} {
				if fresh.GetRaw(field) != orig.GetRaw(field) {
					return errors.New("the namespace balance changed while measuring usage; retry the charge")
				}
			}
			debitNamespaceCredits(e.Record, cost)
			e.Record.Set("credits_hour", now.Format("2006-01-02T15"))
			e.Record.IgnoreUnchangedFields(true)
			e.App = tx
			defer func() { e.App = app }()
			return e.Next()
		})
	})
}

// chargeCredits subtracts cell-hours for the namespaces due at now's UTC minute,
// priced by each tier's credits_per_hour. A namespace is charged at most once per UTC hour.
// Afterwards, every namespace already below zero has its paid cells stopped.
func chargeCredits(app core.App, now time.Time) error {
	billErr := billDueNamespaces(app, now)
	return errors.Join(billErr, stopOverdrawnNamespaces(app))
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
	storage, err := storageCredits(app, base, now, ids)
	if err != nil {
		return err
	}
	for id, cost := range storage {
		usage[id] += cost
	}
	for _, ns := range due {
		cost := usage[ns.Id]
		// Read the balance again: the queries above take time, and an operator may have
		// topped it up meanwhile.
		err := app.RunInTransaction(func(tx core.App) error {
			fresh, err := tx.FindRecordById("namespaces", ns.Id)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && fresh.GetString("credits_hour") == hour) {
				return nil
			}
			if err != nil {
				return err
			}
			debitNamespaceCredits(fresh, cost)
			fresh.Set("credits_hour", hour)
			return tx.Save(fresh)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// namespaceChargeCost measures the past hour for an operator-requested charge.
func namespaceChargeCost(app core.App, id string, now time.Time) (float64, error) {
	base := strings.TrimRight(configString(app, "monitoring.datasource_url"), "/")
	if base == "" {
		return 0, fmt.Errorf("monitoring.datasource_url is not set")
	}
	samples, err := creditSamples(base, now, creditUsageQueryFor([]string{id}))
	if err != nil {
		return 0, err
	}
	tiers, err := app.FindAllRecords("tiers")
	if err != nil {
		return 0, err
	}
	rate := map[string]float64{}
	for _, t := range tiers {
		rate[t.GetString("name")] = t.GetFloat("credits_per_hour")
	}
	var cost float64
	for _, s := range samples {
		if s.namespaceID != id || s.cells == 0 || rate[s.tier] == 0 {
			continue
		}
		cost += s.cells * rate[s.tier]
	}
	storage, err := storageCredits(app, base, now, []string{id})
	if err != nil {
		return 0, err
	}
	return cost + storage[id], nil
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
	if !svc.IsNew() && svc.GetString("tier") == svc.Original().GetString("tier") && svc.GetInt("cell_count") == svc.Original().GetInt("cell_count") &&
		svc.GetString("desired_state") == svc.Original().GetString("desired_state") && svc.GetBool("ondemand") == svc.Original().GetBool("ondemand") {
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
	enabling := svc.GetBool("ondemand") && (svc.IsNew() || !svc.Original().GetBool("ondemand"))
	if enabling {
		newCost = serviceHourlyCredits(app, svc.GetString("tier"), cells, "running")
	}
	if !enabling && newCost+1e-9 < oldCost || newCost <= 0 {
		return nil
	}
	used, err := namespaceUsage(app, ns.Id, svc.Id, "")
	if err != nil {
		return err
	}
	projected := used.CreditsPerHour + newCost
	if enabling {
		var allocated float64
		err := app.DB().NewQuery(`SELECT COALESCE(SUM(t.credits_per_hour),0) FROM cells c JOIN services s ON s.id=c.service JOIN tiers t ON t.id=c.tier WHERE s.namespace={:ns} AND s.id!={:id} AND s.ondemand AND c.desired_state='running'`).Bind(dbx.Params{"ns": ns.Id, "id": svc.Id}).Row(&allocated)
		if err != nil {
			return err
		}
		projected += allocated
	}
	if availableCredits(ns)+1e-9 >= projected {
		return nil
	}
	field := "tier"
	if !svc.IsNew() && svc.GetString("tier") == svc.Original().GetString("tier") {
		field = "cell_count"
	}
	return validation.Errors{field: validation.NewError("validation_credits", fmt.Sprintf(
		"This requires at least $%s in your balance.", formatCreditAmount(projected)))}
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

const namespaceOverdrawnMessage = "This namespace is out of credits."

// namespaceOverdrawn is the debt rule for HTTP volume access. A balance of exactly
// zero is not overdrawn. A system namespace is never overdrawn.
func namespaceOverdrawn(ns *core.Record) bool {
	return ns != nil && ns.GetString("kind") != "system" && availableCredits(ns) < 0
}

// allowedWhileOverdrawn reports whether a volume operation still runs in an overdrawn namespace.
// Storage is billed while the namespace is in debt, so it can still see and remove what it
// stores, to bring that bill down, but it can't add data, change it, or read it out.
func allowedWhileOverdrawn(op string) bool {
	switch op {
	case "list", "stat", "list-parts", "list-uploads", "delete", "delete-many", "abort":
		return true
	}
	return false
}

// checkVolumeOverdrawn refuses op on a volume whose namespace is overdrawn.
func checkVolumeOverdrawn(app core.App, volume *core.Record, op string) error {
	if allowedWhileOverdrawn(op) {
		return nil
	}
	ns, err := app.FindRecordById("namespaces", volume.GetString("namespace"))
	if err != nil {
		return apis.NewNotFoundError("Volume not found.", nil)
	}
	if namespaceOverdrawn(ns) {
		return apis.NewForbiddenError(namespaceOverdrawnMessage, nil)
	}
	return nil
}

// stopOverdrawnNamespaces stops paid cells in every namespace whose balance is below zero.
// A balance of exactly zero is left running. The saved cell count is not changed.
func stopOverdrawnNamespaces(app core.App) error {
	namespaces, err := app.FindRecordsByFilter("namespaces", "credits < 0 && kind != 'system'", "", 0, 0)
	if err != nil {
		return err
	}
	for _, ns := range namespaces {
		if !namespaceOverdrawn(ns) {
			continue
		}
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

// storageHourlyCredits is what a namespace's storage costs for an hour at its size now. Disk is
// repository bytes and volumes with S3 off, S3 is volumes with S3 on. Each is what is used, not
// the size reserved, and each rounds up to the next MB on its own.
func storageHourlyCredits(app core.App, diskBytes, s3Bytes float64) float64 {
	disk, s3 := StoragePrices(app)
	return storageCost(diskBytes, disk) + storageCost(s3Bytes, s3)
}

func storageCost(bytes, price float64) float64 {
	if bytes <= 0 || price <= 0 {
		return 0
	}
	return math.Ceil(bytes/mebibyte) * price
}

// storageCredits is the hour's storage charge for each namespace. A price of 0 or an unset key
// charges nothing and does not query.
func storageCredits(app core.App, base string, now time.Time, namespaceIDs []string) (map[string]float64, error) {
	out := map[string]float64{}
	if len(namespaceIDs) == 0 {
		return out, nil
	}
	diskPrice, s3Price := StoragePrices(app)
	average := func(bytes map[string]float64, metric, selector string) error {
		samples, err := creditSamples(base, now, storageUsageQuery(metric, selector, namespaceIDs))
		if err != nil {
			return err
		}
		for _, s := range samples {
			if s.cells > 0 {
				bytes[s.namespaceID] += s.cells
			}
		}
		return nil
	}
	disk, s3 := map[string]float64{}, map[string]float64{}
	if diskPrice > 0 {
		// Not "= disk": a runner not yet updated reports volumes with no storage_type.
		if err := average(disk, "angelcloud_volume_used_bytes", `,storage_type!~"s3_.*"`); err != nil {
			return nil, err
		}
		if err := average(disk, "angelcloud_repo_used_bytes", ""); err != nil {
			return nil, err
		}
	}
	if s3Price > 0 {
		if err := average(s3, "angelcloud_volume_used_bytes", `,storage_type=~"s3_.*"`); err != nil {
			return nil, err
		}
	}
	for id, n := range disk {
		out[id] += storageCost(n, diskPrice)
	}
	for id, n := range s3 {
		out[id] += storageCost(n, s3Price)
	}
	return out, nil
}

// formatCreditAmount prints stored credits as dollars, divided by 1,000,000,000.
// Up to six decimals, with trailing zeros dropped, so 1000000 is 0.001.
func formatCreditAmount(stored float64) string {
	s := strings.TrimRight(strconv.FormatFloat(stored/1000000000, 'f', 6, 64), "0")
	s = strings.TrimRight(s, ".")
	if s == "" || s == "-" {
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
