package platform

import (
	"encoding/json"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

type activityOperation struct {
	event      activityEvent
	collection string
	before     map[string]any
	external   bool
}

// This registry classifies semantic operations, including read-only POST exclusions.
var activityServiceActions = map[string]string{
	"POST operations/{operation}/invoke": "service.operation_requested",
	"POST deploy":                        "deployment.requested", "POST branches": "service.branch_created",
	"POST build-cache/clear": "service.build_cache_clear_requested", "POST repo/reset": "service.repository_reset_requested",
	"PUT env": "environment.updated", "POST domains": "domain.created", "PUT domains/{domain}/verification": "domain.verification_updated",
	"PUT domains/{domain}/redirect": "domain.redirect_updated", "PUT domains/{domain}/certificate": "domain.certificate_updated",
	"DELETE domains/{domain}/certificate": "domain.certificate_removed", "POST domains/{domain}/check": "domain.check_requested",
	"DELETE domains/{domain}": "domain.deleted", "POST routes": "route.created", "DELETE routes/{route}": "route.deleted",
	"POST webhooks": "webhook.created", "PATCH webhooks/{webhook}": "webhook.updated", "POST webhooks/{webhook}/rotate": "webhook.rotated", "DELETE webhooks/{webhook}": "webhook.deleted",
}

// These handlers authorize OAuth/connection ownership themselves and use the
// shared writer explicitly, with network I/O outside the commit transaction.
var activityExplicitActions = map[string]string{
	"POST backup-connections/google-drive/complete":          "backup.connection_connected",
	"DELETE namespaces/{id}/backup-connections/{connection}": "backup.connection_disconnected",
}

var activityNamespaceActions = map[string]string{
	"POST members": "member.added", "POST secrets": "secret.created", "PATCH secrets/{secret}": "secret.updated", "DELETE secrets/{secret}": "secret.deleted",
	"POST scheduled-jobs": "scheduled_job.created", "PUT scheduled-jobs/{job}": "scheduled_job.updated", "DELETE scheduled-jobs/{job}": "scheduled_job.deleted", "POST scheduled-jobs/{job}/run": "scheduled_job.run_requested",
}
var activityVolumeActions = map[string]string{"POST snapshots": "snapshot.requested", "DELETE snapshots/{snapshot}": "snapshot.deletion_requested", "POST snapshots/{snapshot}/restore": "snapshot.restore_requested"}
var activityCollections = map[string]string{"namespaces": "namespace", "namespace_members": "member", "services": "service", "networks": "network", "volumes": "volume"}

func (p *Platform) activityOperation(e *core.RequestEvent) *activityOperation {
	if e.Auth == nil || (e.Request.Method != "POST" && e.Request.Method != "PUT" && e.Request.Method != "PATCH" && e.Request.Method != "DELETE") {
		return nil
	}
	path := strings.TrimPrefix(e.Request.URL.Path, "/api/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	op := &activityOperation{event: activityEvent{Source: "api", RequestID: randomHex(16), Method: e.Request.Method, Route: e.Request.Pattern, Details: map[string]any{}}}
	op.event.OperationKey = op.event.RequestID
	activityUser(e, &op.event)
	var target *core.Record
	if len(parts) >= 3 && parts[0] == "collections" && parts[2] == "records" {
		c, err := e.App.FindCollectionByNameOrId(parts[1])
		if err != nil {
			return nil
		}
		kind, ok := activityCollections[c.Name]
		if !ok {
			return nil
		}
		op.collection = c.Name
		verb := "updated"
		if e.Request.Method == "POST" {
			verb = "created"
		}
		if e.Request.Method == "DELETE" {
			verb = "deleted"
		}
		if kind == "volume" && verb == "deleted" {
			verb = "deletion_requested"
		}
		op.event.Action = kind + "." + verb
		op.event.ResourceType = kind
		if len(parts) == 4 {
			target, _ = e.App.FindRecordById(c.Name, parts[3])
			if target == nil {
				return nil
			}
		} else if len(parts) == 3 && e.Request.Method == "POST" {
			if c.Name == "namespaces" {
				return op
			}
			info, err := e.RequestInfo()
			if err != nil {
				return nil
			}
			namespace, _ := info.Body["namespace"].(string)
			op.event.Namespace = namespace
		} else {
			return nil
		}
	} else if len(parts) >= 3 && (parts[0] == "services" || parts[0] == "namespaces" || parts[0] == "volumes") {
		collection := parts[0]
		target, _ = e.App.FindRecordById(collection, parts[1])
		if target == nil {
			return nil
		}
		suffix := strings.Join(parts[2:], "/")
		// Replace only registered child ID slots, never store a concrete URL or query.
		for _, name := range []string{"domain", "route", "webhook", "secret", "job", "snapshot", "operation"} {
			if id := e.Request.PathValue(name); id != "" {
				suffix = strings.ReplaceAll(suffix, id, "{"+name+"}")
			}
		}
		key := e.Request.Method + " " + suffix
		switch collection {
		case "services":
			op.event.Action = activityServiceActions[key]
			op.event.ResourceType = "service"
		case "namespaces":
			op.event.Action = activityNamespaceActions[key]
			op.event.ResourceType = "namespace"
		case "volumes":
			op.event.Action = activityVolumeActions[key]
			op.event.ResourceType = "volume"
		}
		if collection == "volumes" && strings.HasPrefix(suffix, "files") {
			if strings.Contains(suffix, "/parts/") {
				return nil
			}
			action := ""
			details := map[string]any{}
			if suffix == "files" {
				var req struct{ Op, Path, Destination string }
				if e.BindBody(&req) != nil {
					return nil
				}
				if !validFileOp(req.Op) || req.Op == "read" || req.Op == "list" {
					return nil
				}
				action = req.Op
				details["path"] = activityText(req.Path)
				details["destination"] = activityText(req.Destination)
			} else if suffix == "files/upload" {
				action = "upload"
				details["path"] = activityText(e.Request.URL.Query().Get("path"))
			} else if strings.HasSuffix(suffix, "/complete") {
				action = "upload"
				var body struct{ Path string }
				if e.BindBody(&body) == nil {
					details["path"] = activityText(body.Path)
				}
			} else if e.Request.Method == "DELETE" {
				action = "upload_aborted"
				details["path"] = activityText(e.Request.URL.Query().Get("path"))
			}
			if action == "" {
				return nil
			}
			if _, err := p.fileAccess(target.Id, e.Auth.Id); err != nil {
				return nil
			}
			op.event.Action = "file." + action
			op.event.Details = details
			op.external = true
		}
		if op.event.Action == "" {
			return nil
		}
		op.collection = collection
	} else if path == "credits/redeem" {
		ns, err := e.App.FindFirstRecordByData("namespaces", "personal_for", e.Auth.Id)
		if err != nil {
			return nil
		}
		target = ns
		op.collection = "namespaces"
		op.event.ResourceType = "namespace"
		op.event.Action = "credits.redeemed"
	} else {
		return nil
	}
	if target != nil {
		op.event.ResourceID = target.Id
		op.event.ResourceName = activityLabel(target)
		op.event.Namespace = target.GetString("namespace")
		if target.Collection().Name == "namespaces" {
			op.event.Namespace = target.Id
		}
		op.before = activityState(target)
	}
	if scope, _ := e.Get(apiKeyNamespace).(string); scope != "" && op.event.Namespace != scope {
		return nil
	}
	ns, err := e.App.FindRecordById("namespaces", op.event.Namespace)
	if err != nil {
		return nil
	}
	if !e.HasSuperuserAuth() && !hasNamespaceAccess(e.App, ns, e.Auth.Id, "writers") {
		return nil
	}
	// Prefer the actual child resource over its owning service/namespace.
	childCollections := map[string]string{"domain": "domains", "route": "service_routes", "webhook": "webhooks", "secret": "secrets", "scheduled_job": "scheduled_jobs", "member": "namespace_members", "snapshot": "volume_snapshots"}
	kind := strings.Split(op.event.Action, ".")[0]
	if collection := childCollections[kind]; collection != "" && !strings.HasPrefix(path, "collections/") {
		op.collection = collection
		op.event.ResourceType = kind
		op.event.ResourceID = ""
		op.event.ResourceName = ""
		op.before = nil
		slot := map[string]string{"scheduled_job": "job", "member": "member", "snapshot": "snapshot"}[kind]
		if slot == "" {
			slot = kind
		}
		if id := e.Request.PathValue(slot); id != "" {
			op.event.ResourceID = id
			if child, err := e.App.FindRecordById(collection, id); err == nil && child.GetString("namespace") == op.event.Namespace {
				op.event.ResourceName = activityLabel(child)
				op.before = activityState(child)
			}
		}
	}

	if !op.external && op.event.Action != "service.operation_requested" && !strings.HasPrefix(path, "collections/") {
		info, err := e.RequestInfo()
		if err == nil {
			fields := []string{}
			for _, field := range append(append([]string{}, activityFields...), "password", "private_key", "passphrase", "secret", "generate", "vars", "keep_last") {
				if _, ok := info.Body[field]; ok {
					fields = append(fields, field)
				}
			}
			if len(fields) > 0 {
				op.event.Details["fields"] = fields
			}
			if op.event.Action == "route.created" {
				if value, ok := info.Body["target_port"].(float64); ok && value >= 0 && value <= 9 && value == float64(int(value)) {
					op.event.Details["target_port"] = int(value)
				}
			}
			for _, field := range []string{"hostname", "path", "target", "ref", "kind", "name"} {
				if value, ok := info.Body[field].(string); ok {
					op.event.Details[field] = activityText(value)
				}
			}
		}
	}
	return op
}
func activityText(text string) string { r := []rune(text); return string(r[:min(len(r), 512)]) }

func (p *Platform) activityMiddleware(e *core.RequestEvent) error {
	op := p.activityOperation(e)
	if op == nil {
		return e.Next()
	}
	// Application mutations run outside the database. Their handler commits the
	// run and accepted event together before dispatch, rather than buffering work
	// inside the generic record transaction.
	if op.event.Action == "service.operation_requested" {
		err := e.Next()
		if err != nil && e.Get("service_operation_accepted") != true {
			op.event.Result, op.event.HTTPStatus, op.event.ErrorCode = activityStatus(err, 0)
			_ = writeActivity(e.App, op.event)
		}
		return err
	}
	originalApp := e.App
	originalResponse := e.Response
	buffer := &activityBuffer{header: originalResponse.Header().Clone()}
	// Streamed writes have their own pending event; never buffer their bodies or replies.
	if op.external {
		return p.externalActivity(e, op.event, e.Next)
	}
	e.Response = buffer
	defer func() { e.App = originalApp; e.Response = originalResponse }()
	// Parse buffered request bodies before reserving the single writer. External
	// file streams and application RPCs have already taken their separate paths.
	_, bodyErr := e.RequestInfo()
	commit := func(next func() error) error { return p.commitActivity(e, op, buffer, next) }
	var err error
	deferred := op.event.Action == "service.branch_created" || op.event.Action == "domain.check_requested" ||
		(op.collection == "services" && (op.event.Action == "service.created" || op.event.Action == "service.updated"))
	if bodyErr != nil {
		err = e.BadRequestError("Could not read request body.", bodyErr)
	} else if deferred {
		committed := false
		e.Set("activity_transaction", func(next func() error) error {
			if committed {
				return e.InternalServerError("Activity transaction already started.", nil)
			}
			committed = true
			return commit(next)
		})
		defer e.Set("activity_transaction", nil)
		err = e.Next()
		if err == nil && !committed {
			err = e.InternalServerError("Activity transaction was not started.", nil)
		}
	} else {
		err = commit(e.Next)
	}
	e.App = originalApp
	if err != nil {
		event := op.event
		event.Result, event.HTTPStatus, event.ErrorCode = activityStatus(err, 0)
		if event.Namespace != "" {
			if logErr := writeActivity(originalApp, event); logErr != nil {
				p.app.Logger().Error("recording failed namespace API activity", "error", logErr)
			}
		}
		return err
	}
	for key, values := range buffer.header {
		originalResponse.Header()[key] = values
	}
	if buffer.status != 0 {
		originalResponse.WriteHeader(buffer.status)
		_, err = originalResponse.Write(buffer.Bytes())
	}
	return err
}

// activityTransaction starts the short commit phase after a handler's preflight.
// Calls outside activity middleware (including background work) run normally.
func activityTransaction(e *core.RequestEvent, next func() error) error {
	if commit, ok := e.Get("activity_transaction").(func(func() error) error); ok {
		return commit(next)
	}
	return next()
}

func (p *Platform) commitActivity(e *core.RequestEvent, op *activityOperation, buffer *activityBuffer, next func() error) error {
	originalApp := e.App
	defer func() { e.App = originalApp }()
	return e.App.RunInTransaction(func(tx core.App) error {
		e.App = tx
		if err := next(); err != nil {
			return err
		}
		event := op.event
		if record, ok := e.Get("activity_record").(*core.Record); ok && record != nil {
			event.ResourceID = record.Id
			event.ResourceName = activityLabel(record)
			if record.Collection().Name == "namespaces" {
				event.Namespace = record.Id
			} else {
				event.Namespace = record.GetString("namespace")
			}
		}
		if event.Namespace == "" {
			return nil
		}
		// A deleted namespace owns no surviving history.
		if _, err := tx.FindRecordById("namespaces", event.Namespace); err != nil {
			return nil
		}
		var response map[string]any
		_ = json.Unmarshal(buffer.Bytes(), &response)
		if event.ResourceID == "" {
			if id, ok := response["id"].(string); ok {
				event.ResourceID = id
				if child, err := tx.FindRecordById(op.collection, id); err == nil && child.GetString("namespace") == event.Namespace {
					event.ResourceName = activityLabel(child)
				}
			}
		}
		if event.Action == "service.branch_created" {
			if service, ok := response["service"].(map[string]any); ok {
				if id, ok := service["id"].(string); ok {
					if branch, err := tx.FindRecordById("services", id); err == nil && branch.GetString("namespace") == event.Namespace {
						event.ResourceID = id
						event.ResourceName = activityLabel(branch)
					}
				}
			}
		}
		details := event.Details
		if op.collection != "" && event.ResourceID != "" {
			after, _ := tx.FindRecordById(op.collection, event.ResourceID)
			if after != nil {
				event.ResourceName = activityLabel(after)
			}
			if strings.HasSuffix(event.Action, ".updated") && after != nil {
				changes := activityChanges(op.before, activityState(after))
				actual, _ := changes["fields"].([]string)
				replacement := false
				if event.Action == "secret.updated" {
					if fields, ok := details["fields"].([]string); ok {
						for _, field := range fields {
							if field == "password" || field == "private_key" || field == "passphrase" || field == "secret" || field == "generate" {
								replacement = true
							}
						}
					}
				}
				if len(actual) == 0 && event.Action != "environment.updated" && !replacement {
					return nil
				}

				for key, value := range changes {
					if key == "fields" {
						if existing, ok := details[key].([]string); ok {
							if actual, ok := value.([]string); ok {
								value = append(existing, actual...)
							}
						}
					}
					details[key] = value
				}
			}
		}
		if changes, ok := e.Get("activity_environment_keys").([]string); ok {
			details["keys"] = changes
		}
		if response["changed"] == false {
			return nil
		}
		for _, key := range []string{"id", "deployment", "credits", "status"} {
			switch value := response[key].(type) {
			case string:
				details["response_"+key] = activityText(value)
			case float64:
				if key == "credits" {
					details["credits"] = value
				}
			case map[string]any:
				if key == "deployment" {
					if id, ok := value["id"].(string); ok {
						details["deployment_id"] = id
					}
				}
			}
		}
		if op.collection == "scheduled_jobs" {
			for _, key := range []string{"expression", "timezone", "kind", "target_id"} {
				if value, ok := response[key].(string); ok {
					details[key] = activityText(value)
				}
			}
			if config, ok := response["config"].(map[string]any); ok {
				if n, ok := config["keep_last"].(float64); ok {
					details["keep_last"] = n
				}
			}
		}
		event.Details = details
		status := buffer.status
		// PocketBase can defer the record API response until the enclosing transaction
		// commits. Its DELETE success response is known before that callback runs.
		if status == 0 && event.Method == "DELETE" {
			status = 204
		}
		event.Result, event.HTTPStatus, event.ErrorCode = activityStatus(nil, status)
		if strings.HasPrefix(event.Action, "deployment.") || strings.Contains(event.Action, "requested") || (event.Action == "environment.updated" && e.Get("activity_async") == true) || event.Action == "service.branch_created" {
			if event.HTTPStatus < 400 {
				event.Result = "accepted"
			}
		}
		if event.Action == "service.branch_created" {
			_, deployed := response["deployment"]
			event.Details["deployment_accepted"] = deployed
			if !deployed {
				event.Result = "succeeded"
			}
		}
		if event.Action == "scheduled_job.run_requested" {
			if state, _ := response["status"].(string); state == "failed" || state == "skipped" {
				event.Result = state
			}
		}
		if err := writeActivity(tx, event); err != nil {
			return e.InternalServerError("Could not record namespace activity.", err)
		}
		return nil
	})
}

func (p *Platform) externalActivity(e *core.RequestEvent, event activityEvent, next func() error) (err error) {
	if event.OperationKey == "" {
		event.OperationKey = randomHex(16)
	}
	event.Result = "pending"
	e.Set("activity_external_details", event.Details)
	if err = writeActivity(p.app, event); err != nil {
		return e.InternalServerError("Could not record namespace activity.", err)
	}
	defer func() {
		panicked := recover()
		result, status, code := activityStatus(err, e.Status())
		if panicked != nil {
			result, status, code = "unknown", 500, "interrupted"
		}
		if failed, ok := event.Details["failed_count"].(int); ok && failed > 0 {
			result, code = "failed", "partial_failure"
		}
		if e.Request.Context().Err() != nil || status >= 500 {
			result = "unknown"
		}
		raw, _ := json.Marshal(event.Details)
		_, logErr := p.app.DB().NewQuery("UPDATE activity_events SET updated={:updated}, details={:details}, result={:result}, http_status={:status}, error_code={:code} WHERE namespace={:ns} AND source={:source} AND operation_key={:key}").Bind(map[string]any{"updated": time.Now().UTC().Format("2006-01-02 15:04:05.000Z"), "details": string(raw), "result": result, "status": status, "code": code, "ns": event.Namespace, "source": event.Source, "key": event.OperationKey}).Execute()
		if logErr != nil {
			p.app.Logger().Error("finalizing external namespace activity", "error", logErr)
		}
		if panicked != nil {
			panic(panicked)
		}
	}()
	return next()
}

// Automatic dispatch builders deliberately accept no HTTP identity.
func automationActivity(app core.App, job, run *core.Record) error {
	if strings.HasPrefix(run.GetString("run_key"), "manual:") {
		return nil
	}
	result := run.GetString("status")
	if result == "running" {
		result = "accepted"
	}
	return writeActivity(app, activityEvent{Namespace: job.GetString("namespace"), OperationKey: job.Id + ":" + run.GetString("run_key"), Source: "schedule", Action: "scheduled_job.dispatched", ActorKind: "schedule", ActorID: job.Id, ActorLabel: activityLabel(job), ResourceType: "scheduled_job", ResourceID: job.Id, ResourceName: activityLabel(job), Result: result, Details: map[string]any{"run_id": run.Id, "run_as": job.GetString("run_as"), "kind": job.GetString("kind"), "target_id": job.GetString("target_id"), "scheduled_for": run.GetString("scheduled_for"), "result_id": run.GetString("result_id")}})
}
