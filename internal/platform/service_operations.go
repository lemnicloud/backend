package platform

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"angelcloud/backend/api"
	rv "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

type serviceRPCWait struct {
	runner  string
	results chan *rv.ServiceRPCResponse
}
type serviceRPCHub struct {
	mu      sync.Mutex
	waiting map[string]serviceRPCWait
}
type rpcTarget struct {
	service, cell, version   *core.Record
	runner, program, workdir string
	generation               uint64
	invocationContext        *api.RPCInvocationContext
	redactValues             map[string]any
	serviceFields            map[string]*api.RPCField
}

type serviceRPCFailure struct{ code string }

func (*serviceRPCFailure) Error() string { return "application RPC failed" }

// Never expose application messages or transport errors: they may contain inputs.
// Only runner codes with fixed, actionable explanations cross the API boundary.
func serviceRPCReadError(err error, fallback string) error {
	code, message := "rpc_unavailable", fallback
	var failure *serviceRPCFailure
	if errors.Is(err, context.DeadlineExceeded) {
		code, message = "rpc_timeout", "The runner timed out while loading runtime operations. Check that the service jail and RPC script are available."
	} else if errors.As(err, &failure) {
		code = failure.code
		switch code {
		case "invalid_descriptor":
			message = "The runner could not load the runtime operation descriptor. Rebuild and restart the runner if descriptor fields were recently added; otherwise check the runtime RPC script and Lua library."
		case "stale_cell":
			message = "The service cell changed or is not available on the runner yet. Refresh Actions once the current release has started."
		case "cell_unavailable":
			message = "The runner could not access the service jail. Check the current deployment and retry."
		case "missing_service_account":
			message = "The runtime has no valid UID 1000 service account. Rebuild the runtime and redeploy the service."
		default:
			code = "rpc_failed"
		}
	}
	result := apis.NewApiError(503, message, nil)
	result.Data = map[string]any{"code": code}
	return result
}

func (p *Platform) bindServiceOperationRoutes(se *core.ServeEvent) error {
	// Interrupted mutations cannot safely be replayed after backend restart.
	if _, err := se.App.DB().NewQuery("UPDATE service_operation_runs SET status='unknown', error_code='backend_restarted' WHERE status IN ('queued','running')").Execute(); err != nil {
		return err
	}
	// Table pages and internal row resolution are read-only activity exclusions.
	// Reading operations, tables, and runs is Read; invoking one changes the app, so it is Write.
	r, svc := newRoutes(se), servicePath("id")
	r.POST("/api/services/{id}/operation-tables/{table}/read", p.interactiveOperation(p.readServiceOperationTable), readAccess(svc)).Bind(apis.BodyLimit(api.RPCMaxBytes))
	r.GET("/api/services/{id}/operations", p.interactiveOperation(p.serviceOperations), readAccess(svc))
	r.POST("/api/services/{id}/operations/inspect", p.interactiveOperation(p.inspectServiceOperation), readAccess(svc))
	r.POST("/api/services/{id}/operations/{operation}/read", p.interactiveOperation(p.readServiceOperation), readAccess(svc)).Bind(apis.BodyLimit(api.RPCMaxBytes))
	r.POST("/api/services/{id}/operations/{operation}/invoke", p.interactiveOperation(requireApproved(p.invokeServiceOperation)), writeAccess(svc).logs("service.operation_requested")).Bind(apis.BodyLimit(api.RPCMaxBytes))
	r.GET("/api/services/{id}/operation-runs", p.listServiceOperationRuns, readAccess(svc))
	r.GET("/api/services/{id}/operation-runs/{run}", p.getServiceOperationRun, readAccess(svc))
	p.app.Cron().MustAdd("pruneServiceOperationRuns", "31 3 * * *", func() {
		_, _ = p.app.DB().NewQuery("DELETE FROM service_operation_runs WHERE status NOT IN ('queued','running') AND created < datetime('now','-7 days')").Execute()
	})
	return nil
}

// operationService is the service in the path, if the caller has role ("readers" or
// "writers") in its namespace. Reading operations needs readers; invoking needs writers.
func operationService(e *core.RequestEvent, role string) (*core.Record, error) {
	s, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return nil, apis.NewNotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", s.GetString("namespace"))
	if err != nil || e.Auth == nil || !canAccess(e.App, e.Auth, ns, role) {
		return nil, apis.NewNotFoundError("Service not found.", nil)
	}
	return s, nil
}
func (p *Platform) operationTarget(e *core.RequestEvent, role string) (*rpcTarget, error) {
	s, err := operationService(e, role)
	if err != nil {
		return nil, err
	}
	if s.GetInt("cell_count") != 1 {
		return nil, apis.NewBadRequestError("Operations currently require a single-cell service.", nil)
	}
	// A runtime may need its setup action before opening its listening port.
	// Keep release/version/generation pinning, but allow the current starting jail.
	cells, err := interactiveCells(e.Request.Context(), e.App, s)
	if err != nil {
		return nil, err
	}
	var cell *core.Record
	for _, c := range cells {
		if c.GetString("release") == s.GetString("release") {
			cell = c
			break
		}
	}
	if cell == nil {
		return nil, apis.NewApiError(409, "Waiting for a starting or running cell on the current release.", nil)
	}
	rel, err := e.App.FindRecordById("releases", cell.GetString("release"))
	if err != nil {
		return nil, apis.NewApiError(409, "The deployed release is unavailable.", nil)
	}
	v, err := e.App.FindRecordById("runtime_versions", rel.GetString("runtime_version"))
	if err != nil || !shellPath(v.GetString("rpc")) {
		return nil, apis.NewBadRequestError("This deployed runtime has no management RPC. Deploy a version with RPC support.", nil)
	}
	runner := cell.GetString("runner")
	if !p.runnerConnected(runner) || !p.runnerCan(runner, rv.Capability_CAPABILITY_SERVICE_RPC) {
		return nil, apis.NewApiError(503, "The runner does not support service operations yet.", nil)
	}
	dir := "/srv"
	if r := strings.Trim(s.GetString("root_dir"), "/"); r != "" {
		dir += "/" + r
	}
	return &rpcTarget{service: s, cell: cell, version: v, runner: runner, program: v.GetString("rpc"), workdir: dir}, nil
}
func (p *Platform) acceptServiceRPC(runner string, res *rv.ServiceRPCResponse) {
	h := &p.rpcHub
	h.mu.Lock()
	w, ok := h.waiting[res.RequestId]
	h.mu.Unlock()
	if !ok || w.runner != runner {
		return
	}
	if !res.Done {
		select {
		case w.results <- res:
		default:
		}
		return
	}
	// Progress may be dropped under backpressure; the final result must not be.
	for {
		select {
		case w.results <- res:
			return
		default:
			select {
			case <-w.results:
			default:
			}
		}
	}
}
func (p *Platform) callServiceRPC(ctx context.Context, t *rpcTarget, method rv.ServiceRPCMethod, operation string, values map[string]any, digest string, onEvent func(*rv.RPCEvent), extra ...*rv.ServiceRPCRequest) (*rv.ServiceRPCResponse, error) {
	id := randomHex(16)
	h := &p.rpcHub
	w := serviceRPCWait{t.runner, make(chan *rv.ServiceRPCResponse, 64)}
	h.mu.Lock()
	if h.waiting == nil {
		h.waiting = map[string]serviceRPCWait{}
	}
	h.waiting[id] = w
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.waiting, id); h.mu.Unlock() }()
	if p.runnerSrv == nil {
		return nil, errors.New("runner unavailable")
	}
	req := &rv.ServiceRPCRequest{RequestId: id, CellId: t.cell.Id, CellGeneration: t.generation, RuntimeVersion: t.version.Id, Program: t.program, Workdir: t.workdir, Method: method, Operation: operation, Values: api.RPCValuesToProto(values), DescriptorHash: digest}
	if len(extra) > 0 {
		req.Table = extra[0].Table
		req.TableQuery = extra[0].TableQuery
	}
	if method == rv.ServiceRPCMethod_SERVICE_RPC_INVOKE {
		req.Context = t.invocationContext.Proto()
	}
	if err := p.runnerSrv.push(ctx, t.runner, &rv.BackendToRunner{Body: &rv.BackendToRunner_ServiceRpcRequest{ServiceRpcRequest: req}}); err != nil {
		return nil, err
	}
	for {
		select {
		case r := <-w.results:
			if r.Event != nil && onEvent != nil {
				onEvent(r.Event)
			}
			if r.Done {
				if r.Event != nil && r.Event.Type == "error" && method != rv.ServiceRPCMethod_SERVICE_RPC_INVOKE {
					return nil, &serviceRPCFailure{code: r.Event.Code}
				}
				return r, nil
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
func (p *Platform) operationDescriptor(ctx context.Context, t *rpcTarget) (*api.RPCDescriptor, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := p.callServiceRPC(ctx, t, rv.ServiceRPCMethod_SERVICE_RPC_DESCRIBE, "", nil, "", nil)
	if err != nil {
		return nil, serviceRPCReadError(err, "Could not load management operations. Check the runner connection and retry.")
	}
	t.generation = r.CellGeneration
	d := api.RPCDescriptorFromProto(r.GetDescriptor_())
	if d == nil || d.Validate() != nil {
		return nil, apis.NewBadRequestError("The runtime returned an invalid operation descriptor.", nil)
	}
	if d.HasServiceFields() && !p.runnerCan(t.runner, rv.Capability_CAPABILITY_SERVICE_RPC_SERVICES) {
		return nil, apis.NewApiError(503, "Rebuild and restart the runner to enable service selectors.", nil)
	}
	return d, nil
}
func (p *Platform) serviceOperations(e *core.RequestEvent) error {
	t, err := p.operationTarget(e, "readers")
	if err != nil {
		return err
	}
	d, err := p.operationDescriptor(e.Request.Context(), t)
	if err != nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(200, map[string]any{"descriptor": d, "descriptor_hash": d.Hash(), "runtime_version": t.version.Id, "post_install_operations": postInstallOperations(d)})
}

// postInstallOperations lists visible first-setup operations in descriptor order, the
// same sequence the console walks after creating a service whose runtime has them.
func postInstallOperations(d *api.RPCDescriptor) []string {
	if d == nil {
		return []string{}
	}
	keys := d.OperationOrder
	if len(keys) == 0 {
		keys = slices.Sorted(maps.Keys(d.Operations))
	}
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		if op := d.Operations[key]; op != nil && op.PostInstall && !op.Hidden {
			out = append(out, key)
		}
	}
	return out
}
func (p *Platform) inspectServiceOperation(e *core.RequestEvent) error {
	t, err := p.operationTarget(e, "readers")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(e.Request.Context(), 30*time.Second)
	defer cancel()
	r, err := p.callServiceRPC(ctx, t, rv.ServiceRPCMethod_SERVICE_RPC_INSPECT, "", nil, "", nil)
	if err != nil {
		return serviceRPCReadError(err, "Application state could not be read. Check the runner connection and retry.")
	}
	if r.Inspection == nil {
		return apis.NewApiError(503, "Application state could not be read.", nil)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(200, r.Inspection)
}

type rpcFormRequest struct {
	RuntimeVersion string                    `json:"runtime_version"`
	Values         map[string]any            `json:"values"`
	DescriptorHash string                    `json:"descriptor_hash"`
	RequestKey     string                    `json:"request_key"`
	Context        *api.RPCInvocationContext `json:"context,omitempty"`
}

func readRPCBody(e *core.RequestEvent) (rpcFormRequest, error) {
	var b rpcFormRequest
	raw, err := io.ReadAll(io.LimitReader(e.Request.Body, api.RPCMaxBytes+1))
	if err != nil || api.DecodeRPC(raw, &b) != nil {
		return b, apis.NewBadRequestError("Invalid operation request.", nil)
	}
	return b, nil
}
func (p *Platform) readServiceOperation(e *core.RequestEvent) error {
	t, err := p.operationTarget(e, "readers")
	if err != nil {
		return err
	}
	d, err := p.operationDescriptor(e.Request.Context(), t)
	if err != nil {
		return err
	}
	key := e.Request.PathValue("operation")
	op := d.Operations[key]
	if op == nil || op.Type == "message" || !op.Read || op.Hidden {
		return apis.NewBadRequestError("This operation does not provide current values.", nil)
	}
	ctx, cancel := context.WithTimeout(e.Request.Context(), 30*time.Second)
	defer cancel()
	r, err := p.callServiceRPC(ctx, t, rv.ServiceRPCMethod_SERVICE_RPC_READ, key, nil, d.Hash(), nil)
	if err != nil {
		return serviceRPCReadError(err, "Current values could not be read. Check the runner connection and retry.")
	}
	if r.Read == nil {
		return apis.NewApiError(503, "Current values could not be read.", nil)
	}
	values := api.RPCValuesFromProto(r.Read.Values)
	for k := range values {
		f := op.Fields[k]
		if f == nil || f.IsPassword() {
			return apis.NewBadRequestError("Invalid current-value response.", nil)
		}
	}
	fields := map[string]any{}
	for k, v := range r.Read.SecretsSet {
		if f := op.Fields[k]; f != nil && f.IsPassword() {
			fields[k] = map[string]bool{"is_set": v}
		}
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(200, map[string]any{"values": values, "fields": fields})
}
func (p *Platform) invokeServiceOperation(e *core.RequestEvent) error {
	t, err := p.operationTarget(e, "writers")
	if err != nil {
		return err
	}
	body, err := readRPCBody(e)
	if err != nil {
		return err
	}
	key := e.Request.PathValue("operation")
	if !api.RPCKey.MatchString(body.RequestKey) {
		return apis.NewBadRequestError("A valid request_key is required.", nil)
	}
	// An accepted retry returns the original run before reading application state.
	old, _ := e.App.FindFirstRecordByFilter("service_operation_runs", "service={:s} && actor={:a} && request_key={:k}", dbx.Params{"s": t.service.Id, "a": e.Auth.Id, "k": body.RequestKey})
	if old != nil {
		if old.GetString("operation") != key || old.GetString("context_hash") != body.Context.Hash() {
			return apis.NewApiError(409, "Request key already used.", nil)
		}
		return e.JSON(202, old)
	}
	d, err := p.operationDescriptor(e.Request.Context(), t)
	if err != nil {
		return err
	}
	op := d.Operations[key]
	if op == nil {
		return apis.NewNotFoundError("Operation not found.", nil)
	}
	if op.Type == "message" {
		return apis.NewBadRequestError("Message operations are instructions and cannot be executed.", nil)
	}
	if body.DescriptorHash != d.Hash() || body.RuntimeVersion != t.version.Id {
		return apis.NewApiError(409, "Operations changed. Reopen this form.", nil)
	}
	merged, err := p.resolveServiceInvocation(e.Request.Context(), t, d, key, body.Context, body.Values)
	if err != nil {
		return err
	}
	if err := validateRPCServices(e.App, t.service, op.Fields, merged); err != nil {
		return err
	}
	t.serviceFields = op.Fields
	t.invocationContext = body.Context
	t.redactValues = merged
	col, err := e.App.FindCollectionByNameOrId("service_operation_runs")
	if err != nil {
		return err
	}
	run := core.NewRecord(col)
	event := activityEvent{Namespace: t.service.GetString("namespace"), Source: "api", Action: "service.operation_requested", OperationKey: "service-operation:" + t.service.Id + ":" + e.Auth.Id + ":" + body.RequestKey, ResourceType: "service", ResourceID: t.service.Id, ResourceName: activityLabel(t.service), Result: "accepted", Method: "POST", Route: e.Request.Pattern, HTTPStatus: 202}
	activityUser(e, &event)
	err = e.App.RunInTransaction(func(tx core.App) error {
		for k, v := range map[string]any{"namespace": event.Namespace, "service": t.service.Id, "actor": e.Auth.Id, "operation": key, "request_key": body.RequestKey, "runtime_version": t.version.Id, "cell": t.cell.Id, "descriptor_hash": d.Hash(), "context_hash": body.Context.Hash(), "status": "queued", "events": []any{}} {
			run.Set(k, v)
		}
		if err := tx.Save(run); err != nil {
			return apis.NewApiError(409, "Another operation is active, or this request was already accepted.", nil)
		}
		event.RequestID = run.Id
		event.Details = map[string]any{"operation": key, "execution_id": run.Id, "runtime_version": t.version.Id}
		if err := writeActivity(tx, event); err != nil {
			return e.InternalServerError("Could not record operation activity.", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	e.Set("service_operation_accepted", true)
	// Inputs only live in this short-lived dispatch goroutine, never in the record.
	// Send the validated copy for submitted fields: ResolveValues converts
	// command-line strings to their field types, while table-bound fields are
	// resolved again by the runner from the context.
	rpcValues := make(map[string]any, len(body.Values))
	for k := range body.Values {
		if v, ok := merged[k]; ok {
			rpcValues[k] = v
		}
	}
	go p.executeServiceOperation(t, run.Id, key, rpcValues, d.Hash())
	return e.JSON(202, run)
}
func (p *Platform) executeServiceOperation(t *rpcTarget, id, key string, values map[string]any, digest string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	events := []*rv.RPCEvent{}
	size := 0
	save := func(status, code string) {
		r, err := p.app.FindRecordById("service_operation_runs", id)
		if err != nil {
			return
		}
		r.Set("status", status)
		r.Set("error_code", code)
		r.Set("events", events)
		_ = p.app.Save(r)
	}
	if len(t.serviceFields) > 0 {
		source, err := p.app.FindRecordById("services", t.service.Id)
		if err != nil || validateRPCServices(p.app, source, t.serviceFields, t.redactValues) != nil {
			events = append(events, &rv.RPCEvent{Type: "error", Code: "stale_service", Message: "The service configuration or endpoint is no longer valid. Reopen the form and check the address."})
			save("failed", "stale_service")
			return
		}
	}
	save("running", "")
	res, err := p.callServiceRPC(ctx, t, rv.ServiceRPCMethod_SERVICE_RPC_INVOKE, key, values, digest, func(ev *rv.RPCEvent) {
		// Never persist literal submitted strings in diagnostics or field errors.
		safe := &rv.RPCEvent{Type: ev.Type, Success: ev.Success, Code: ev.Code, Fields: map[string]string{}}
		redact := func(s string) string {
			redactions := t.redactValues
			if redactions == nil {
				redactions = values
			}
			for _, v := range redactions {
				if text, ok := v.(string); ok && text != "" {
					s = strings.ReplaceAll(s, text, "[redacted]")
				}
			}
			if len(s) > 4000 {
				s = s[:4000]
			}
			return s
		}
		safe.Message = redact(ev.Message)
		for k, v := range ev.Fields {
			if _, ok := values[k]; ok {
				safe.Fields[k] = redact(v)
			}
		}
		safe.Code = redact(safe.Code)
		if !api.RPCKey.MatchString(safe.Code) {
			safe.Code = ""
		}
		b, _ := json.Marshal(safe)
		size += len(b)
		if size < 1<<20 {
			events = append(events, safe)
		}
		save("running", "")
	})
	if err != nil || res == nil || res.Event == nil {
		save("unknown", "execution_interrupted")
		return
	}
	ev := res.Event
	if ev.Type == "result" && ev.Success {
		save("succeeded", "")
	} else if ev.Code == "execution_unknown" {
		save("unknown", ev.Code)
	} else {
		save("failed", "operation_failed")
	}
}
func (p *Platform) listServiceOperationRuns(e *core.RequestEvent) error {
	s, err := operationService(e, "readers")
	if err != nil {
		return err
	}
	runs, err := e.App.FindRecordsByFilter("service_operation_runs", "service={:s}", "-created", 20, 0, dbx.Params{"s": s.Id})
	if err != nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(200, map[string]any{"items": runs})
}
func (p *Platform) getServiceOperationRun(e *core.RequestEvent) error {
	s, err := operationService(e, "readers")
	if err != nil {
		return err
	}
	r, err := e.App.FindRecordById("service_operation_runs", e.Request.PathValue("run"))
	if err != nil || r.GetString("service") != s.Id {
		return apis.NewNotFoundError("Execution not found.", nil)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(http.StatusOK, r)
}
