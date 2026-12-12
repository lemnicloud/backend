package platform

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
)

type activityEvent struct {
	Namespace, RequestID, OperationKey, Action, Source, ActorKind, ActorID, ActorLabel string
	ResourceType, ResourceID, ResourceName, Result, Method, Route, ErrorCode           string
	HTTPStatus                                                                         int
	Details                                                                            map[string]any
}

// No caller can pass a serialized record or request body to the writer. Builders
// select the small subset of fields that readers are allowed to see.
func writeActivity(app core.App, event activityEvent) error {
	if event.Namespace == "" {
		return nil
	}
	if event.OperationKey == "" {
		event.OperationKey = randomHex(16)
	}
	if event.Source == "" {
		event.Source = "api"
	}
	raw, err := json.Marshal(event.Details)
	if err != nil {
		return err
	}
	if len(raw) > 8192 {
		event.Details = map[string]any{"truncated": true}
	}
	return app.RunInTransaction(func(tx core.App) error {
		count, err := tx.CountRecords("activity_events", dbx.HashExp{"namespace": event.Namespace, "source": event.Source, "operation_key": event.OperationKey})
		if err != nil {
			return err
		}
		if count > 0 {
			return nil
		}
		var next struct {
			N int64 `db:"n"`
		}
		if err := tx.DB().NewQuery("UPDATE _angelcloud_activity_sequence SET value=value+1 WHERE id=1 RETURNING value AS n").One(&next); err != nil {
			return err
		}
		c, err := tx.FindCollectionByNameOrId("activity_events")
		if err != nil {
			return err
		}
		r := core.NewRecord(c)
		fields := map[string]any{"namespace": event.Namespace, "sequence": next.N, "request_id": event.RequestID, "operation_key": event.OperationKey, "action": event.Action, "source": event.Source, "actor_kind": event.ActorKind, "actor_id": event.ActorID, "actor_label": event.ActorLabel, "resource_type": event.ResourceType, "resource_id": event.ResourceID, "resource_name": event.ResourceName, "result": event.Result, "http_method": event.Method, "route": event.Route, "http_status": event.HTTPStatus, "error_code": event.ErrorCode, "details": event.Details}
		for key, value := range fields {
			r.Set(key, value)
		}
		return tx.Save(r)
	})
}

var activityFields = strings.Fields("credits monthly_allowance_credit limit_cpu limit_memory_mb limit_storage_mb limit_networks limit_pages limit_repo_mb limit_build_seconds limit_build_mb mount_path name level avatar run_as kind type tier cell_count ondemand desired_state network service path size_mb s3 public spa root volume region runtime stay_current repo_url ref root_dir build_script entrypoint port additional_ports target_port edge_configs compiled target_binary source_filename source_code git_secret git_provider git_installation git_repo_id git_repo git_default_branch auto_deploy role user enabled expression timezone config verification_method redirect_url certificate")
var activityValueFields = strings.Fields("credits monthly_allowance_credit limit_cpu limit_memory_mb limit_storage_mb limit_networks limit_pages limit_repo_mb limit_build_seconds limit_build_mb mount_path level tier cell_count ondemand desired_state network service path size_mb s3 public spa root volume region runtime stay_current type compiled role user run_as enabled expression timezone git_provider auto_deploy")

func activityState(r *core.Record) map[string]any {
	out := map[string]any{}
	if r == nil {
		return out
	}
	for _, key := range activityFields {
		out[key] = r.Get(key)
	}
	return out
}
func activityChanges(before, after map[string]any) map[string]any {
	changed := []string{}
	values := map[string]any{}
	for _, key := range activityFields {
		if !reflect.DeepEqual(before[key], after[key]) {
			changed = append(changed, key)
			for _, safe := range activityValueFields {
				if key == safe {
					values[key] = map[string]any{"from": before[key], "to": after[key]}
				}
			}
		}
	}
	sort.Strings(changed)
	return map[string]any{"fields": changed, "changes": values}
}
func activityLabel(r *core.Record) string {
	if r == nil {
		return ""
	}
	for _, key := range []string{"name", "slug", "handle", "id"} {
		if value := r.GetString(key); value != "" {
			return string([]rune(value)[:min(len([]rune(value)), 128)])
		}
	}
	return r.Id
}
func activityUser(e *core.RequestEvent, event *activityEvent) {
	if isAPIKey(e.Auth) {
		event.ActorKind = "api_key"
		event.ActorID = e.Auth.Id
		event.ActorLabel = "API key " + e.Auth.GetString("name")
		if id := e.Auth.GetString("oauth_client"); id != "" {
			if client, err := e.App.FindRecordById("oauth_clients", id); err == nil {
				event.ActorLabel = "API key " + activityLabel(client)
			}
		}
		if user, err := e.App.FindRecordById("users", e.Auth.GetString("user")); isUserKey(e.Auth) && err == nil {
			event.ActorLabel += " of " + activityLabel(user)
		}
		return
	}
	event.ActorKind = "user"
	if e.HasSuperuserAuth() || isNamespaceSuperadmin(e.Auth) {
		event.ActorKind = "operator"
	}
	event.ActorID = e.Auth.Id
	event.ActorLabel = activityLabel(e.Auth)
}
func activityStatus(err error, status int) (string, int, string) {
	if err != nil {
		var apiErr *router.ApiError
		if errors.As(err, &apiErr) {
			status = apiErr.Status
		} else {
			status = 500
		}
	}
	if status == 0 {
		status = 200
	}
	if status >= 400 {
		return "failed", status, fmt.Sprintf("http_%d", status)
	}
	if status == 202 {
		return "accepted", status, ""
	}
	return "succeeded", status, ""
}

type activityBuffer struct {
	header http.Header
	bytes.Buffer
	status int
}

func (w *activityBuffer) Header() http.Header { return w.header }
func (w *activityBuffer) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *activityBuffer) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	return w.Buffer.Write(b)
}
func (w *activityBuffer) Status() int   { return w.status }
func (w *activityBuffer) Written() bool { return w.status != 0 }

func (p *Platform) bindActivity() {
	// Request hooks only capture the primary target, never unrestricted model saves.
	capture := func(e *core.RecordRequestEvent) error { e.Set("activity_record", e.Record); return e.Next() }
	commitService := func(e *core.RecordRequestEvent) error {
		return activityTransaction(e.RequestEvent, func() error {
			if e.Auth != nil && !e.HasSuperuserAuth() {
				ns, err := e.App.FindRecordById("namespaces", e.Record.GetString("namespace"))
				if err != nil || !canAccess(e.App, e.Auth, ns, "writers") {
					return e.NotFoundError("Service not found.", nil)
				}
			}
			if err := requireServicePortAdmin(e); err != nil {
				return err
			}
			if !e.Record.IsNew() {
				current, err := e.App.FindRecordById("services", e.Record.Id)
				if err != nil {
					return e.NotFoundError("Service not found.", nil)
				}
				if !reflect.DeepEqual(current.FieldsData(), e.Record.Original().FieldsData()) {
					return e.Error(409, "The service changed while checking the request. Refresh and retry.", nil)
				}
			}
			if _, err := serviceTrafficPolicy(e.App, e.Record, true); err != nil {
				return e.BadRequestError(err.Error(), nil)
			}
			if err := e.Next(); err != nil {
				return err
			}
			// The default routes commit with the service whose create request
			// the backend seeded (only creates set the flag).
			if !runtimeDefaultsSeeded(e) || e.Record.GetString("parent") != "" {
				return nil
			}
			return createRuntimeDefaultRoutes(e.App, e.Record)
		})
	}
	p.app.OnRecordCreateRequest("services").BindFunc(commitService)
	p.app.OnRecordUpdateRequest("services").BindFunc(commitService)
	p.app.OnRecordCreateRequest().BindFunc(capture)
	p.app.OnRecordUpdateRequest().BindFunc(capture)
	p.app.OnRecordDeleteRequest().BindFunc(capture)
	p.app.Cron().MustAdd("pruneNamespaceActivity", "23 3 * * *", func() {
		if err := pruneActivity(p.app, time.Now().UTC()); err != nil {
			p.app.Logger().Error("pruning namespace activity", "error", err)
		}
	})
	p.app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		// A pending external write from an earlier process has an unknowable outcome.
		if _, err := se.App.DB().NewQuery("UPDATE activity_events SET result='unknown' WHERE result='pending'").Execute(); err != nil {
			return err
		}
		newRoutes(se).GET("/api/namespaces/{id}/activity", p.listActivity, readAccess(namespacePath("id")))
		se.Router.Bind(&hook.Handler[*core.RequestEvent]{Id: "namespaceActivity", Priority: 1, Func: p.activityMiddleware})
		return se.Next()
	})
}

type activityCursor struct {
	Sequence  int64  `json:"s"`
	Namespace string `json:"n"`
	Filter    string `json:"f"`
}

func (p *Platform) listActivity(e *core.RequestEvent) error {
	ns, err := e.App.FindRecordById("namespaces", e.Request.PathValue("id"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "readers") {
		return e.NotFoundError("Namespace not found.", nil)
	}
	q := e.Request.URL.Query()
	limit := 50
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > 100 {
			return e.BadRequestError("Limit must be between 1 and 100.", nil)
		}
	}
	filters := []string{"action", "source", "actor_id", "resource_type", "resource_id", "result", "since", "until"}
	selected := map[string]string{}
	params := dbx.Params{"ns": ns.Id}
	conditions := []string{"namespace = {:ns}"}
	for _, key := range filters {
		value := q.Get(key)
		if value == "" {
			continue
		}
		if len(value) > 512 {
			return e.BadRequestError("Invalid activity filter.", nil)
		}
		selected[key] = value
		if key == "since" || key == "until" {
			t, err := time.Parse(time.RFC3339, value)
			if err != nil {
				return e.BadRequestError("Times must use RFC3339.", nil)
			}
			params[key] = t.UTC().Format("2006-01-02 15:04:05.000Z")
			op := ">="
			if key == "until" {
				op = "<="
			}
			conditions = append(conditions, "created "+op+" {:"+key+"}")
		} else {
			params[key] = value
			conditions = append(conditions, key+" = {:"+key+"}")
		}
	}
	raw, _ := json.Marshal(selected)
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	if len(q.Get("cursor")) > 2048 {
		return e.BadRequestError("Invalid activity cursor.", nil)
	}
	if q.Get("cursor") != "" {
		raw, err := base64.RawURLEncoding.DecodeString(q.Get("cursor"))
		var cursor activityCursor
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Namespace != ns.Id || cursor.Filter != digest || cursor.Sequence < 1 {
			return e.BadRequestError("Invalid activity cursor.", nil)
		}
		params["seq"] = cursor.Sequence
		conditions = append(conditions, "sequence < {:seq}")
	}
	rows, err := e.App.FindRecordsByFilter("activity_events", strings.Join(conditions, " && "), "-sequence", limit+1, 0, params)
	if err != nil {
		return err
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		raw, _ := json.Marshal(activityCursor{Sequence: int64(rows[len(rows)-1].GetFloat("sequence")), Namespace: ns.Id, Filter: digest})
		next = base64.RawURLEncoding.EncodeToString(raw)
	}
	if rows == nil {
		rows = []*core.Record{}
	}
	return e.JSON(200, map[string]any{"items": rows, "next_cursor": next})
}

// Bounded daily pruning cannot monopolize the namespace database indefinitely.
func pruneActivity(app core.App, now time.Time) error {
	for batch := 0; batch < 10; batch++ {
		rows, err := app.FindRecordsByFilter("activity_events", "created < {:cutoff}", "created", 500, 0, dbx.Params{"cutoff": now.UTC().AddDate(0, 0, -90).Format("2006-01-02 15:04:05.000Z")})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := app.Delete(row); err != nil {
				return err
			}
		}
		if len(rows) < 500 {
			return nil
		}
	}
	return nil
}
