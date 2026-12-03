package platform

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

const (
	obsRange           = 24 * time.Hour
	obsPageMax         = 500
	obsSeries          = 12
	obsPoints          = 181
	obsPayload         = 2 << 20
	obsPointBudget     = 500 // Keep structured responses below the MCP output limit.
	obsLogBudget       = 38 << 10
	obsLogDefaultLimit = 50
	obsLogMaxLimit     = 50
	obsSampleLimit     = 25
)

var obsNotConfigured = errors.New("telemetry not configured")
var obsSlots = make(chan struct{}, 16)
var obsClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type obsWindow struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}
type obsScope struct {
	Window      obsWindow `json:"window"`
	ServiceID   string    `json:"service_id"`
	Service     string    `json:"service"`
	NamespaceID string    `json:"namespace_id"`
}
type obsPoint struct {
	At    time.Time `json:"at"`
	Value float64   `json:"value"`
}
type obsSummary struct {
	Samples int       `json:"sample_count"`
	Min     float64   `json:"min"`
	Max     float64   `json:"max"`
	MaxAt   time.Time `json:"max_at"`
	Last    float64   `json:"last"`
	LastAt  time.Time `json:"last_at"`
}
type obsMetricSeries struct {
	Name          string     `json:"metric"`
	Unit          string     `json:"unit"`
	Cell          string     `json:"cell_id,omitempty"`
	Summary       obsSummary `json:"summary"`
	Gaps          int        `json:"missing_points"`
	Points        []obsPoint `json:"points,omitempty"`
	PointsOmitted bool       `json:"points_omitted,omitempty"`
}
type obsMetricResult struct {
	Status    string            `json:"status"`
	Step      int               `json:"step_seconds"`
	Group     string            `json:"group_by"`
	Series    []obsMetricSeries `json:"series"`
	Truncated bool              `json:"truncated"`
}
type obsRow struct {
	Timestamp  time.Time `json:"timestamp"`
	Source     string    `json:"source"`
	Message    string    `json:"message,omitempty"`
	Cell       string    `json:"cell_id,omitempty"`
	Release    string    `json:"release_id,omitempty"`
	HTTPStatus int       `json:"status,omitempty"`
	Method     string    `json:"method,omitempty"`
	Path       string    `json:"path,omitempty"`
	Truncated  bool      `json:"truncated,omitempty"`
}
type obsBucket struct {
	Source string    `json:"source"`
	Start  time.Time `json:"start"`
	Count  uint64    `json:"count"`
}
type obsCounts struct {
	Status  string      `json:"status"`
	Step    int         `json:"step_seconds"`
	Total   uint64      `json:"total"`
	Peak    *obsBucket  `json:"peak,omitempty"`
	Buckets []obsBucket `json:"buckets,omitempty"`
}
type obsLogs struct {
	Status    string   `json:"status"`
	Entries   []obsRow `json:"entries"`
	Next      string   `json:"next_cursor,omitempty"`
	Truncated bool     `json:"truncated"`
}
type obsLogOptions struct {
	Sources    []string `json:"sources"`
	Contains   string   `json:"contains,omitempty"`
	HTTPStatus string   `json:"status,omitempty"`
	Cell       string   `json:"cell_id,omitempty"`
	Release    string   `json:"release_id,omitempty"`
	Limit      int      `json:"limit"`
}
type obsSource struct {
	obsScope
	metricsURL string
	logsURL    string
	account    int
}

func obsSelectService(e *core.RequestEvent) (*core.Record, *core.Record, error) {
	e.Response.Header().Set("Cache-Control", "no-store")
	ns, err := e.App.FindRecordById("namespaces", e.Request.PathValue("id"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "readers") {
		return nil, nil, e.NotFoundError("Service not found.", nil)
	}
	service := e.Request.PathValue("service")
	if len(service) > 128 || service == "" || strings.ContainsAny(service, "/\\") || strings.ContainsFunc(service, unicode.IsControl) {
		return nil, nil, e.BadRequestError("Use a service name or record ID.", nil)
	}
	// Prefer an ID in the selected namespace; names are resolved in that namespace only.
	rows, err := e.App.FindRecordsByFilter("services", "namespace = {:ns} && (id = {:service} || name = {:service})", "id", 2, 0, dbx.Params{"ns": ns.Id, "service": service})
	if err != nil {
		return nil, nil, err
	}
	for _, s := range rows {
		if s.Id == service {
			return ns, s, nil
		}
	}
	if len(rows) != 1 {
		return nil, nil, e.NotFoundError("Service not found.", nil)
	}
	return ns, rows[0], nil
}
func obsQuery(e *core.RequestEvent, allowed ...string) (url.Values, error) {
	q, err := url.ParseQuery(e.Request.URL.RawQuery)
	if err != nil {
		return nil, e.BadRequestError("Invalid query parameters.", nil)
	}
	for k, v := range q {
		if !(slices.Contains(allowed, k) || k == "since" || k == "from" || k == "to") || len(v) != 1 || v[0] == "" {
			return nil, e.BadRequestError("Unknown, repeated, or empty query parameter.", nil)
		}
	}
	return q, nil
}
func obsParseWindow(q url.Values, now time.Time) (obsWindow, error) {
	from, to, since := q.Get("from"), q.Get("to"), q.Get("since")
	if from != "" || to != "" {
		a, ea := time.Parse(time.RFC3339, from)
		b, eb := time.Parse(time.RFC3339, to)
		if ea != nil || eb != nil || since != "" || !b.After(a) || b.Sub(a) > obsRange || b.After(now.Add(time.Minute)) {
			return obsWindow{}, errors.New("Use --since or both --from and --to (RFC3339), with a window of at most 24 hours.")
		}
		return obsWindow{a.UTC(), b.UTC()}, nil
	}
	d := 30 * time.Minute
	if since != "" {
		var err error
		if d, err = time.ParseDuration(since); err != nil || d < time.Second || d > obsRange {
			return obsWindow{}, errors.New("since must be a duration from 1s to 24h.")
		}
	}
	b := now.UTC().Truncate(time.Second)
	return obsWindow{b.Add(-d), b}, nil
}
func obsStep(v string, w obsWindow) (time.Duration, error) {
	for _, step := range []struct {
		name string
		size time.Duration
	}{{"30s", 30 * time.Second}, {"1m", time.Minute}, {"5m", 5 * time.Minute}, {"10m", 10 * time.Minute}} {
		if (v == "" || v == "auto" || v == step.name) && w.To.Sub(w.From)/step.size < obsPoints {
			return step.size, nil
		}
	}
	return 0, errors.New("Use step auto, 30s, 1m, 5m, or 10m; choose a larger step for a long window.")
}
func obsContext(e *core.RequestEvent, ns, svc *core.Record, w obsWindow) obsSource {
	return obsSource{
		obsScope:   obsScope{Window: w, ServiceID: svc.Id, Service: svc.GetString("name"), NamespaceID: ns.Id},
		metricsURL: strings.TrimRight(configString(e.App, "monitoring.datasource_url"), "/"),
		logsURL:    strings.TrimRight(configString(e.App, logsVictoriaURLKey), "/"), account: ns.GetInt("logs_account_id"),
	}
}
func obsRequest(ctx context.Context, base, path string, q url.Values, account int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	select {
	case obsSlots <- struct{}{}:
		defer func() { <-obsSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, strings.NewReader(q.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if account > 0 {
		req.Header.Set("AccountID", strconv.Itoa(account))
		req.Header.Set("ProjectID", "0")
	}
	resp, err := obsClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("telemetry upstream HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, obsPayload+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > obsPayload {
		return nil, errors.New("telemetry upstream result exceeded the size cap")
	}
	return raw, nil
}
func obsCSV(v string, defaults, allowed []string) ([]string, error) {
	if v == "" {
		return defaults, nil
	}
	list := strings.Split(v, ",")
	if len(list) > len(allowed) {
		return nil, errors.New("Too many selections.")
	}
	var out []string
	for _, x := range list {
		if !slices.Contains(allowed, x) || slices.Contains(out, x) {
			return nil, errors.New("Unknown or repeated selection.")
		}
		out = append(out, x)
	}
	return out, nil
}
func obsFail(e *core.RequestEvent, err error) error {
	status, code, msg := http.StatusBadGateway, "unavailable", "Telemetry upstream is unavailable. Try a narrower window or retry later."
	if errors.Is(err, obsNotConfigured) {
		status, code, msg = http.StatusServiceUnavailable, "not_configured", "This telemetry source is not configured."
	}
	return e.JSON(status, map[string]any{"status": status, "code": code, "message": msg})
}
func obsState(err error) string {
	if errors.Is(err, obsNotConfigured) {
		return "not_configured"
	}
	if err != nil {
		return "unavailable"
	}
	return "ok"
}
func obsMetricQuery(ctx context.Context, s obsSource, metrics []string, group string, step time.Duration, summariesOnly bool) (obsMetricResult, error) {
	result := obsMetricResult{Status: "no_data", Step: int(step / time.Second), Group: group, Series: []obsMetricSeries{}}
	if s.metricsURL == "" {
		return result, obsNotConfigured
	}
	remaining := obsPointBudget
	for _, name := range metrics {
		metric, unit := "angelcloud_cell_cpu_percent", "percent_of_one_core"
		if name == "memory" {
			metric, unit = "angelcloud_cell_memory_bytes", "bytes"
		}
		// Last raw sample in each bounded bucket. Do not carry an older sample across missing buckets.
		sel := fmt.Sprintf(`last_over_time(%s{namespace_id=%s,service_id=%s}[%s])`, metric, strconv.Quote(s.NamespaceID), strconv.Quote(s.ServiceID), min(step, s.Window.To.Sub(s.Window.From)).String())
		expr := "sum(" + sel + ")"
		if group == "cell" {
			expr = "sum by (cell_id) (" + sel + ")"
		}
		raw, err := obsRequest(ctx, s.metricsURL, "/api/v1/query_range", url.Values{
			"query": {expr}, "extra_label": {"namespace_id=" + s.NamespaceID, "service_id=" + s.ServiceID},
			"start": {s.Window.From.Add(min(step, s.Window.To.Sub(s.Window.From))).Format(time.RFC3339Nano)}, "end": {s.Window.To.Format(time.RFC3339Nano)},
			"step": {strconv.Itoa(int(step / time.Second))}, "timeout": {"4s"}, "limit": {strconv.Itoa(obsSeries + 1)}, "deny_partial_response": {"1"},
		}, 0)
		if err != nil {
			return result, err
		}
		var reply struct {
			Status    string
			IsPartial bool `json:"isPartial"`
			Data      struct {
				ResultType string
				Result     []struct {
					Metric map[string]string
					Values []structPair
				}
			}
		}
		if json.Unmarshal(raw, &reply) != nil || reply.Status != "success" || reply.IsPartial || reply.Data.ResultType != "matrix" {
			return result, errors.New("invalid or partial metrics reply")
		}
		answer := reply.Data.Result
		slices.SortFunc(answer, func(a, b struct {
			Metric map[string]string
			Values []structPair
		}) int {
			return strings.Compare(a.Metric["cell_id"], b.Metric["cell_id"])
		})
		if len(answer) > obsSeries {
			result.Truncated = true
			answer = answer[:obsSeries]
		}
		for _, row := range answer {
			x := obsMetricSeries{Name: name, Unit: unit, Cell: row.Metric["cell_id"]}
			if group == "cell" && x.Cell == "" {
				continue
			}
			if len(row.Values) > obsPoints {
				return result, errors.New("too many metric points")
			}
			for _, p := range row.Values {
				if !p.Valid || p.At.Before(s.Window.From) || p.At.After(s.Window.To) {
					continue
				}
				if x.Summary.Samples == 0 || p.Value < x.Summary.Min {
					x.Summary.Min = p.Value
				}
				if x.Summary.Samples == 0 || p.Value > x.Summary.Max {
					x.Summary.Max, x.Summary.MaxAt = p.Value, p.At
				}
				x.Summary.Samples++
				x.Summary.Last, x.Summary.LastAt = p.Value, p.At
				if !summariesOnly {
					x.Points = append(x.Points, obsPoint{p.At, p.Value})
				}
			}
			if x.Summary.Samples > 0 {
				x.Gaps = max(0, max(1, int(s.Window.To.Sub(s.Window.From)/step))-x.Summary.Samples)
				if len(x.Points) > remaining {
					x.Points, x.PointsOmitted, result.Truncated = nil, true, true
				}
				remaining -= len(x.Points)
				result.Series = append(result.Series, x)
			}
		}
	}
	if len(result.Series) > 0 {
		result.Status = "ok"
	}
	return result, nil
}

type structPair struct {
	At    time.Time
	Value float64
	Valid bool
}

func (p *structPair) UnmarshalJSON(raw []byte) error {
	var pair []json.RawMessage
	if json.Unmarshal(raw, &pair) != nil || len(pair) != 2 {
		return errors.New("bad metric value")
	}
	var ts float64
	var val string
	if json.Unmarshal(pair[0], &ts) != nil || json.Unmarshal(pair[1], &val) != nil {
		return errors.New("bad metric value")
	}
	x, err := strconv.ParseFloat(val, 64)
	if err != nil {
		return errors.New("invalid metric value")
	}
	p.Valid = !math.IsNaN(x) && !math.IsInf(x, 0)
	sec, frac := math.Modf(ts)
	p.At = time.Unix(int64(sec), int64(math.Round(frac*1e9))).UTC()
	p.Value = x
	return nil
}
func obsMetricsOptions(q url.Values, w obsWindow) ([]string, string, time.Duration, error) {
	list, err := obsCSV(q.Get("metrics"), []string{"cpu", "memory"}, []string{"cpu", "memory"})
	if err != nil {
		return nil, "", 0, err
	}
	group := q.Get("group_by")
	if group == "" {
		group = "service"
	}
	if group != "cell" && group != "service" {
		return nil, "", 0, errors.New("group-by must be service or cell.")
	}
	step, err := obsStep(q.Get("step"), w)
	return list, group, step, err
}
func (p *Platform) serviceMetrics(e *core.RequestEvent) error {
	ns, svc, err := obsSelectService(e)
	if err != nil {
		return err
	}
	q, err := obsQuery(e, "metrics", "group_by", "step")
	if err != nil {
		return err
	}
	w, err := obsParseWindow(q, time.Now())
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	list, group, step, err := obsMetricsOptions(q, w)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	s := obsContext(e, ns, svc, w)
	result, err := obsMetricQuery(e.Request.Context(), s, list, group, step, false)
	if err != nil {
		return obsFail(e, err)
	}
	return e.JSON(200, struct {
		obsScope
		obsMetricResult
		Requested []string `json:"requested_metrics"`
	}{s.obsScope, result, list})
}
func obsLogParams(q url.Values) (obsLogOptions, error) {
	defaults := []string{"app", "http"}
	if q.Get("status") != "" {
		defaults = []string{"http"}
	} else if q.Get("cell") != "" || q.Get("release") != "" {
		defaults = []string{"app", "build"}
	}
	sources, err := obsCSV(q.Get("source"), defaults, []string{"app", "http", "build"})
	if err != nil {
		return obsLogOptions{}, err
	}
	o := obsLogOptions{Sources: sources, Contains: q.Get("contains"), HTTPStatus: q.Get("status"), Cell: q.Get("cell"), Release: q.Get("release"), Limit: obsLogDefaultLimit}
	if len(o.Contains) > 120 || strings.ContainsFunc(o.Contains, unicode.IsControl) {
		return o, errors.New("contains must be at most 120 bytes without control characters.")
	}
	for _, v := range []string{o.Cell, o.Release} {
		if len(v) > 80 || strings.ContainsFunc(v, unicode.IsControl) {
			return o, errors.New("Invalid cell or release identifier.")
		}
	}
	if slices.Contains(sources, "http") && (o.Cell != "" || o.Release != "") {
		return o, errors.New("HTTP logs do not carry cell or release filters.")
	}
	if o.HTTPStatus != "" {
		if len(sources) != 1 || sources[0] != "http" {
			return o, errors.New("status requires HTTP as the only source.")
		}
		v := o.HTTPStatus
		if len(v) != 3 || v[0] < '1' || v[0] > '5' || (v[1:] != "xx" && (v[1] < '0' || v[1] > '9' || v[2] < '0' || v[2] > '9')) {
			return o, errors.New("status must be an HTTP status or class, such as 502 or 5xx.")
		}
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > obsLogMaxLimit {
			return o, fmt.Errorf("limit must be between 1 and %d.", obsLogMaxLimit)
		}
		o.Limit = n
	}
	return o, nil
}
func obsLogQuery(s obsSource, o obsLogOptions) string {
	src := make([]string, 0, len(o.Sources))
	for _, x := range o.Sources {
		src = append(src, logsqlQuote(x))
	}
	query := `service_id:=` + logsqlQuote(s.ServiceID) + ` source:in(` + strings.Join(src, ",") + ")"
	if o.Contains != "" {
		// Match the HTTP method/path only, never the query string or combined log.
		if slices.Contains(o.Sources, "http") {
			httpSearch := `request.method:*` + logsqlQuote(o.Contains) + `*`
			if !strings.ContainsAny(o.Contains, "?#") {
				httpSearch += ` OR request.uri:~` + logsqlQuote(`^/[^?#]*`+regexp.QuoteMeta(o.Contains))
			}
			query += ` ((source:="http" (` + httpSearch + `)) OR (NOT source:="http" _msg:*` + logsqlQuote(o.Contains) + `*))`
		} else {
			query += ` _msg:*` + logsqlQuote(o.Contains) + `*`
		}
	}
	if o.HTTPStatus != "" {
		if strings.HasSuffix(o.HTTPStatus, "xx") {
			n := string(o.HTTPStatus[0])
			query += " status:range[" + n + "00," + n + "99]"
		} else {
			query += " status:=" + logsqlQuote(o.HTTPStatus)
		}
	}
	if o.Cell != "" {
		query += " cell_id:=" + logsqlQuote(o.Cell)
	}
	if o.Release != "" {
		query += " release_id:=" + logsqlQuote(o.Release)
	}
	return query
}
func obsLogValues(w obsWindow, query string) url.Values {
	return url.Values{"query": {query}, "start": {w.From.Format(time.RFC3339Nano)}, "end": {w.To.Format(time.RFC3339Nano)}, "timeout": {"4s"}}
}
func obsCrop(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}
func obsLogEntries(ctx context.Context, s obsSource, o obsLogOptions, offset int) (obsLogs, error) {
	result := obsLogs{Status: "no_matches", Entries: []obsRow{}}
	if s.logsURL == "" || s.account < 1 {
		return result, obsNotConfigured
	}
	query := obsLogQuery(s, o) + fmt.Sprintf(` | sort by (_time desc, _stream_id, _msg, status, request.uri) offset %d limit %d | fields _time, source, _msg, cell_id, release_id, status, request.method, request.uri`, offset, o.Limit+1)
	raw, err := obsRequest(ctx, s.logsURL, "/select/logsql/query", obsLogValues(s.Window, query), s.account)
	if err != nil {
		return result, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	used := 0
	for {
		var v map[string]string
		if err := dec.Decode(&v); err != nil {
			if err == io.EOF {
				break
			}
			return result, err
		}
		if len(result.Entries) >= o.Limit {
			result.Truncated = true
			break
		}
		at, err := time.Parse(time.RFC3339Nano, v["_time"])
		if err != nil || at.Before(s.Window.From) || !at.Before(s.Window.To) || !slices.Contains(o.Sources, v["source"]) {
			return result, errors.New("unexpected log row")
		}
		r := obsRow{Timestamp: at.UTC(), Source: v["source"]}
		if r.Source == "http" {
			r.HTTPStatus, _ = strconv.Atoi(v["status"])
			r.Method, _ = obsCrop(v["request.method"], 16)
			// HTTP _msg contains client IP, headers and query. Never return it.
			target := v["request.uri"]
			if strings.HasPrefix(target, "/") && !strings.HasPrefix(target, "//") {
				path, _, _ := strings.Cut(target, "?")
				path, _, _ = strings.Cut(path, "#")
				r.Path, r.Truncated = obsCrop(path, 256)
			}
		} else {
			r.Cell, _ = obsCrop(v["cell_id"], 80)
			r.Release, _ = obsCrop(v["release_id"], 80)
			r.Message, r.Truncated = obsCrop(v["_msg"], 600)
		}
		encoded, err := json.Marshal(r)
		if err != nil {
			return result, err
		}
		used += len(encoded) + 1
		if used > obsLogBudget {
			result.Truncated = true
			break
		}
		result.Entries = append(result.Entries, r)
	}
	if len(result.Entries) > 0 {
		result.Status = "ok"
	}
	return result, nil
}
func obsLogCounts(ctx context.Context, s obsSource, o obsLogOptions, step time.Duration, summary bool) (obsCounts, error) {
	result := obsCounts{Status: "no_matches", Step: int(step / time.Second)}
	if s.logsURL == "" || s.account < 1 {
		return result, obsNotConfigured
	}
	for _, source := range o.Sources {
		part := o
		part.Sources = []string{source}
		q := obsLogValues(s.Window, obsLogQuery(s, part))
		q.Set("step", step.String())
		raw, err := obsRequest(ctx, s.logsURL, "/select/logsql/hits", q, s.account)
		if err != nil {
			return result, err
		}
		var v struct {
			Hits []struct {
				Timestamps []time.Time
				Values     []uint64
			}
		}
		if json.Unmarshal(raw, &v) != nil || v.Hits == nil || len(v.Hits) > 1 {
			return result, errors.New("invalid logs count response")
		}
		for _, series := range v.Hits {
			if len(series.Timestamps) != len(series.Values) || len(series.Values) > obsPoints+2 {
				return result, errors.New("invalid log buckets")
			}
			for i, n := range series.Values {
				start := series.Timestamps[i].UTC()
				if start.Before(s.Window.From) {
					start = s.Window.From
				}
				if !start.Before(s.Window.To) || n == 0 {
					continue
				}
				bucket := obsBucket{source, start, n}
				result.Total += n
				if result.Peak == nil || n > result.Peak.Count {
					result.Peak = &bucket
				}
				if !summary {
					result.Buckets = append(result.Buckets, bucket)
				}
			}
		}
	}
	if result.Total > 0 {
		result.Status = "ok"
	}
	if !summary && result.Buckets == nil {
		result.Buckets = []obsBucket{}
	}
	slices.SortFunc(result.Buckets, func(a, b obsBucket) int {
		if c := a.Start.Compare(b.Start); c != 0 {
			return c
		}
		return strings.Compare(a.Source, b.Source)
	})
	return result, nil
}

type obsCursor struct {
	Window      obsWindow `json:"window"`
	Offset      int       `json:"offset"`
	Fingerprint string    `json:"fingerprint"`
}

func obsFingerprint(s obsSource, o obsLogOptions) string {
	b, _ := json.Marshal(struct {
		obsScope
		obsLogOptions
	}{s.obsScope, o})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func (p *Platform) serviceLogs(e *core.RequestEvent) error {
	ns, svc, err := obsSelectService(e)
	if err != nil {
		return err
	}
	q, err := obsQuery(e, "source", "contains", "status", "cell", "release", "view", "step", "limit", "cursor")
	if err != nil {
		return err
	}
	o, err := obsLogParams(q)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	view := q.Get("view")
	if view == "" {
		view = "entries"
	}
	if view != "entries" && view != "counts" {
		return e.BadRequestError("view must be entries or counts.", nil)
	}
	if (view == "entries" && q.Has("step")) || (view == "counts" && (q.Has("cursor") || q.Has("limit"))) {
		return e.BadRequestError("Use step for counts, or limit and cursor for entries.", nil)
	}
	now := time.Now()
	var cursor obsCursor
	if v := q.Get("cursor"); v != "" {
		if len(v) > 700 || q.Has("since") || q.Has("from") || q.Has("to") {
			return e.BadRequestError("Use the cursor in place of time flags.", nil)
		}
		raw, err := base64.RawURLEncoding.DecodeString(v)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Offset < 1 || cursor.Offset >= obsPageMax {
			return e.BadRequestError("Invalid cursor.", nil)
		}
		q.Set("from", cursor.Window.From.Format(time.RFC3339Nano))
		q.Set("to", cursor.Window.To.Format(time.RFC3339Nano))
	}
	w, err := obsParseWindow(q, now)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	s := obsContext(e, ns, svc, w)
	if view == "counts" {
		step, err := obsStep(q.Get("step"), w)
		if err != nil {
			return e.BadRequestError(err.Error(), nil)
		}
		counts, err := obsLogCounts(e.Request.Context(), s, o, step, false)
		if err != nil {
			return obsFail(e, err)
		}
		return e.JSON(200, struct {
			obsScope
			obsCounts
			Filters obsLogOptions `json:"filters"`
			View    string        `json:"view"`
		}{s.obsScope, counts, o, view})
	}
	fingerprint := obsFingerprint(s, o)
	if cursor.Offset > 0 && cursor.Fingerprint != fingerprint {
		return e.BadRequestError("Use the same service, filters and limit with the cursor.", nil)
	}
	readOpts := o
	readOpts.Limit = min(readOpts.Limit, obsPageMax-cursor.Offset)
	result, err := obsLogEntries(e.Request.Context(), s, readOpts, cursor.Offset)
	if err != nil {
		return obsFail(e, err)
	}
	if next := cursor.Offset + len(result.Entries); result.Truncated && next < obsPageMax {
		b, _ := json.Marshal(obsCursor{w, next, fingerprint})
		result.Next = base64.RawURLEncoding.EncodeToString(b)
	}
	return e.JSON(200, struct {
		obsScope
		obsLogs
		Filters obsLogOptions `json:"filters"`
		View    string        `json:"view"`
	}{s.obsScope, result, o, view})
}

type obsDeployment struct {
	ID        string    `json:"id"`
	ReleaseID string    `json:"release_id"`
	Status    string    `json:"status"`
	Kind      string    `json:"kind"`
	Created   time.Time `json:"created"`
}

func (p *Platform) serviceObserve(e *core.RequestEvent) error {
	ns, svc, err := obsSelectService(e)
	if err != nil {
		return err
	}
	q, err := obsQuery(e)
	if err != nil {
		return err
	}
	w, err := obsParseWindow(q, time.Now())
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	s := obsContext(e, ns, svc, w)
	deployments, err := e.App.FindRecordsByFilter("deployments", "namespace = {:ns} && service = {:svc} && created <= {:to}", "-created,-id", 5, 0, dbx.Params{"ns": ns.Id, "svc": svc.Id, "to": w.To.Format("2006-01-02 15:04:05.000Z")})
	if err != nil {
		return err
	}
	recent := make([]obsDeployment, 0, len(deployments))
	for _, d := range deployments {
		recent = append(recent, obsDeployment{d.Id, d.GetString("release"), d.GetString("status"), d.GetString("kind"), d.GetDateTime("created").Time().UTC()})
	}
	ctx, cancel := context.WithTimeout(e.Request.Context(), 6*time.Second)
	defer cancel()
	step, _ := obsStep("", w)
	var wg sync.WaitGroup
	var metrics obsMetricResult
	var counts obsCounts
	var samples, app obsLogs
	var metricErr, countErr, sampleErr, appErr error
	failures := obsLogOptions{Sources: []string{"http"}, HTTPStatus: "5xx", Limit: obsSampleLimit}
	wg.Go(func() { metrics, metricErr = obsMetricQuery(ctx, s, []string{"cpu", "memory"}, "service", step, true) })
	wg.Go(func() { counts, countErr = obsLogCounts(ctx, s, failures, step, true) })
	wg.Go(func() { samples, sampleErr = obsLogEntries(ctx, s, failures, 0) })
	wg.Go(func() {
		app, appErr = obsLogEntries(ctx, s, obsLogOptions{Sources: []string{"app"}, Limit: obsSampleLimit}, 0)
	})
	wg.Wait()
	// Do not present partial results from a failed section as an empty healthy result.
	sections := map[string]any{"deployments": recent}
	for _, x := range []struct {
		name  string
		value any
		err   error
	}{
		{"metrics", metrics, metricErr}, {"http_errors", counts, countErr}, {"http_error_samples", samples, sampleErr}, {"app_log_samples", app, appErr},
	} {
		if x.err != nil {
			sections[x.name] = map[string]string{"status": obsState(x.err)}
		} else {
			sections[x.name] = x.value
		}
	}
	return e.JSON(200, struct {
		obsScope
		Sections map[string]any `json:"sections"`
	}{s.obsScope, sections})
}
