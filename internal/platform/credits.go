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
}

// chargeCredits subtracts cell-hours for the namespaces due at now's UTC minute,
// priced by each tier's credits_per_hour. A namespace is charged at most once per UTC hour.
func chargeCredits(app core.App, now time.Time) error {
	base := strings.TrimRight(configString(app, "monitoring.datasource_url"), "/")
	if base == "" {
		return nil
	}
	now = now.UTC()
	hour := now.Format("2006-01-02T15")
	due, err := app.FindRecordsByFilter("namespaces",
		"credits_minute = {:m} && kind != 'system' && credits_hour != {:h}",
		"", 0, 0, dbx.Params{"m": now.Minute(), "h": hour})
	if err != nil {
		return err
	}
	if len(due) == 0 {
		return nil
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
