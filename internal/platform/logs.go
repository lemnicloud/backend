package platform

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

var allowedLogRanges = map[string]bool{"15m": true, "1h": true, "6h": true, "24h": true}

type serviceLog struct {
	ID        string `json:"id"`
	Time      string `json:"time"`
	Message   string `json:"message"`
	Level     string `json:"level"`
	ReleaseID string `json:"release_id"`
	CellID    string `json:"cell_id"`
	Stream    string `json:"stream"`
	Truncated bool   `json:"truncated"`
}

func (p *Platform) readableService(e *core.RequestEvent) (*core.Record, error) {
	svc, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return nil, e.NotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || e.Auth == nil || !slices.Contains(ns.GetStringSlice("readers"), e.Auth.Id) {
		return nil, e.NotFoundError("Service not found.", nil)
	}
	return svc, nil
}

func serviceLogConfig(e *core.RequestEvent) (string, error) {
	base := strings.TrimRight(configString(e.App, logsVictoriaURLKey), "/")
	if base == "" {
		return "", e.NotFoundError("Service logging isn't configured.", nil)
	}
	return base, nil
}

func validateLogSearch(e *core.RequestEvent) (string, error) {
	q := e.Request.URL.Query().Get("q")
	if len(q) > 256 {
		return "", e.BadRequestError("Search text must be at most 256 characters.", nil)
	}
	return q, nil
}

func serviceLogQuery(search string) string {
	if search == "" {
		return "*"
	}
	return `_msg:~` + strconv.Quote("(?i)"+regexp.QuoteMeta(search))
}

// logTenant is the namespace's VictoriaLogs AccountID. Tenant 0 holds logs from before
// tenants existed, and a service must not read it.
func logTenant(e *core.RequestEvent, svc *core.Record) (int, error) {
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		return 0, e.NotFoundError("Service not found.", nil)
	}
	account := ns.GetInt("logs_account_id")
	if account < 1 {
		return 0, e.Error(http.StatusServiceUnavailable, "Service logs are unavailable.", nil)
	}
	return account, nil
}

func setLogTenant(req *http.Request, account int) {
	req.Header.Set("AccountID", strconv.Itoa(account))
	req.Header.Set("ProjectID", "0")
}

func victoriaLogValues(serviceID, search string) url.Values {
	filter, _ := json.Marshal(map[string]string{"service_id": serviceID})
	return url.Values{
		"query":                []string{serviceLogQuery(search)},
		"extra_stream_filters": []string{string(filter)},
	}
}

func (p *Platform) serviceLogs(e *core.RequestEvent) error {
	svc, err := p.readableService(e)
	if err != nil {
		return err
	}
	base, err := serviceLogConfig(e)
	if err != nil {
		return err
	}
	rangeValue := e.Request.URL.Query().Get("range")
	if rangeValue == "" {
		rangeValue = "15m"
	}
	if !allowedLogRanges[rangeValue] {
		return e.BadRequestError("Range must be one of 15m, 1h, 6h, or 24h.", nil)
	}
	limit := 500
	if raw := e.Request.URL.Query().Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 500 {
			return e.BadRequestError("Limit must be between 1 and 500.", nil)
		}
	}
	search, err := validateLogSearch(e)
	if err != nil {
		return err
	}
	account, err := logTenant(e, svc)
	if err != nil {
		return err
	}
	values := victoriaLogValues(svc.Id, search)
	values.Set("start", "-"+rangeValue)
	values.Set("limit", strconv.Itoa(limit))
	ctx, cancel := context.WithTimeout(e.Request.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/select/logsql/query?"+values.Encode(), nil)
	if err != nil {
		return e.Error(http.StatusServiceUnavailable, "Service logs are unavailable.", nil)
	}
	setLogTenant(req, account)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return e.Error(http.StatusServiceUnavailable, "Service logs are unavailable.", nil)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return e.Error(http.StatusServiceUnavailable, "Service logs are unavailable.", nil)
	}
	logs, err := decodeVictoriaLogs(res.Body, limit)
	if err != nil {
		return e.Error(http.StatusServiceUnavailable, "Service logs are unavailable.", nil)
	}
	sort.SliceStable(logs, func(i, j int) bool { return logs[i].Time < logs[j].Time })
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(http.StatusOK, map[string]any{"items": logs})
}

func decodeVictoriaLogs(r io.Reader, limit int) ([]serviceLog, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	logs := make([]serviceLog, 0)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			return nil, err
		}
		logs = append(logs, normalizeVictoriaLog(raw))
		if len(logs) > limit {
			logs = logs[len(logs)-limit:]
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return logs, nil
}

func normalizeVictoriaLog(raw map[string]any) serviceLog {
	stringField := func(name string) string {
		value, _ := raw[name].(string)
		return value
	}
	truncated, _ := raw["truncated"].(bool)
	// VictoriaLogs drops trailing zeros from the fraction. A fixed width keeps the time
	// sortable as text, here and in the console.
	logTime := stringField("_time")
	if t, err := time.Parse(time.RFC3339Nano, logTime); err == nil {
		logTime = t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
	}
	return serviceLog{
		ID: stringField("log_id"), Time: logTime, Message: stringField("_msg"),
		Level: stringField("level"), ReleaseID: stringField("release_id"), CellID: stringField("cell_id"),
		Stream: stringField("stream"), Truncated: truncated,
	}
}

func (p *Platform) tailServiceLogs(e *core.RequestEvent) error {
	svc, err := p.readableService(e)
	if err != nil {
		return err
	}
	base, err := serviceLogConfig(e)
	if err != nil {
		return err
	}
	search, err := validateLogSearch(e)
	if err != nil {
		return err
	}
	account, err := logTenant(e, svc)
	if err != nil {
		return err
	}
	values := victoriaLogValues(svc.Id, search)
	values.Set("start_offset", "10s")
	req, err := http.NewRequestWithContext(e.Request.Context(), http.MethodGet, base+"/select/logsql/tail?"+values.Encode(), nil)
	if err != nil {
		return e.Error(http.StatusServiceUnavailable, "Live service logs are unavailable.", nil)
	}
	setLogTenant(req, account)
	// VictoriaLogs answers a tail only once it has a first line, so the stream opens (and
	// keeps alive) before asking: a quiet service would otherwise leave the request hanging.
	// A failure after this point ends the stream, and the console reconnects.
	e.Response.Header().Set("Content-Type", "text/event-stream")
	e.Response.Header().Set("Cache-Control", "no-store")
	e.Response.Header().Set("X-Accel-Buffering", "no")
	e.Response.WriteHeader(http.StatusOK)
	if err := e.Flush(); err != nil {
		return nil
	}

	type scanResult struct {
		line []byte
		err  error
	}
	lines := make(chan scanResult)
	go func() {
		defer close(lines)
		res, err := http.DefaultClient.Do(req)
		if err == nil && (res.StatusCode < 200 || res.StatusCode >= 300) {
			res.Body.Close()
			err = fmt.Errorf("victorialogs tail: %s", res.Status)
		}
		if err != nil {
			select {
			case lines <- scanResult{err: err}:
			case <-e.Request.Context().Done():
			}
			return
		}
		defer res.Body.Close()
		scanner := bufio.NewScanner(res.Body)
		scanner.Buffer(make([]byte, 64<<10), 1<<20)
		for scanner.Scan() {
			line := append([]byte(nil), scanner.Bytes()...)
			select {
			case lines <- scanResult{line: line}:
			case <-e.Request.Context().Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case lines <- scanResult{err: err}:
			case <-e.Request.Context().Done():
			}
		}
	}()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-e.Request.Context().Done():
			return nil
		case <-keepalive.C:
			if _, err := io.WriteString(e.Response, ": keepalive\n\n"); err != nil {
				return nil
			}
			if err := e.Flush(); err != nil {
				return nil
			}
		case result, ok := <-lines:
			if !ok || result.err != nil {
				return nil
			}
			var raw map[string]any
			if json.Unmarshal(result.line, &raw) != nil {
				continue
			}
			payload, _ := json.Marshal(normalizeVictoriaLog(raw))
			if _, err := fmt.Fprintf(e.Response, "data: %s\n\n", payload); err != nil {
				return nil
			}
			if err := e.Flush(); err != nil {
				return nil
			}
		}
	}
}
