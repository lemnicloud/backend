package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// The deployment card shows the end of the build. VictoriaLogs keeps the rest.
const buildLogReadMax = 256 << 10

// releaseBuildLog returns one release's build output from that namespace's VictoriaLogs tenant.
func (p *Platform) releaseBuildLog(e *core.RequestEvent) error {
	svc, err := domainService(e, "readers")
	if err != nil {
		return err
	}
	rel, err := e.App.FindRecordById("releases", e.Request.PathValue("release"))
	if err != nil || rel.GetString("service") != svc.Id {
		return e.NotFoundError("Release not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		return e.NotFoundError("Release not found.", nil)
	}
	account := ns.GetInt("logs_account_id")
	base := strings.TrimRight(configString(e.App, logsVictoriaURLKey), "/")
	if account < 1 || base == "" {
		return e.JSON(http.StatusOK, map[string]any{"log": ""})
	}
	log, err := queryBuildLog(e.Request.Context(), base, account, rel.Id)
	if err != nil {
		e.App.Logger().Error("reading build log", "release", rel.Id, "error", err)
		return e.InternalServerError("Couldn't read the build log.", nil)
	}
	return e.JSON(http.StatusOK, map[string]any{"log": log})
}

// queryBuildLog reads a release's build lines, newest first from VictoriaLogs, and
// returns the tail in chronological order.
func queryBuildLog(ctx context.Context, base string, account int, releaseID string) (string, error) {
	query := fmt.Sprintf(`source:="build" release_id:=%s _time:10y | sort by (_time) desc | limit 4000`, logsqlQuote(releaseID))
	form := url.Values{"query": {query}}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/select/logsql/query", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("AccountID", fmt.Sprintf("%d", account))
	req.Header.Set("ProjectID", "0")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return "", fmt.Errorf("VictoriaLogs returned %s: %s", res.Status, strings.TrimSpace(string(body)))
	}
	var lines []string
	var size int
	truncated := false
	dec := json.NewDecoder(io.LimitReader(res.Body, 8<<20))
	for {
		var row struct {
			Msg string `json:"_msg"`
		}
		if err := dec.Decode(&row); err == io.EOF {
			break
		} else if err != nil {
			return "", err
		}
		if size >= buildLogReadMax {
			truncated = true
			break
		}
		lines = append(lines, row.Msg)
		size += len(row.Msg) + 1
	}
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	text := strings.Join(lines, "\n")
	if truncated {
		text = "[earlier output omitted]\n" + text
	}
	return text, nil
}

func logsqlQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
