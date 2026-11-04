package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

// Average cells over the past hour, one sample a minute, per service and tier.
const creditUsageQuery = `sum_over_time(angelcloud_service_cells[1h:1m]) / scalar(count_over_time(vector(1)[1h:1m]))`

func (p *Platform) bindCredits() {
	// Minute 0 of every hour. The query looks back one hour from then.
	p.app.Cron().MustAdd("chargeCredits", "@hourly", func() {
		if err := chargeCredits(p.app, time.Now()); err != nil {
			p.app.Logger().Error("charging credits", "error", err)
		}
	})
}

// chargeCredits subtracts each namespace's cell-hours, priced by its tiers'
// credits_per_hour. A namespace is charged at most once per UTC hour.
func chargeCredits(app core.App, now time.Time) error {
	base := strings.TrimRight(configString(app, "monitoring.datasource_url"), "/")
	if base == "" {
		return nil
	}
	samples, err := creditSamples(base, now)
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
	hour := now.UTC().Format("2006-01-02T15")
	namespaces, err := app.FindAllRecords("namespaces")
	if err != nil {
		return err
	}
	for _, ns := range namespaces {
		if ns.GetString("kind") == "system" || ns.GetString("credits_hour") == hour {
			continue
		}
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

func creditSamples(base string, now time.Time) ([]creditSample, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	endpoint := base + "/api/v1/query?time=" + strconv.FormatInt(now.Unix(), 10) + "&query=" + url.QueryEscape(creditUsageQuery)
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
