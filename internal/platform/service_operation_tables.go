package platform

import (
	"angelcloud/backend/api"
	rv "angelcloud/backend/api/runner/v1"
	"context"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"io"
	"time"
)

func (p *Platform) readOperationTable(ctx context.Context, t *rpcTarget, d *api.RPCDescriptor, key string, q api.RPCTableQuery) (*api.RPCTableRead, error) {
	if d.Tables[key] == nil || q.Validate() != nil {
		return nil, apis.NewBadRequestError("Invalid table query.", nil)
	}
	if !p.runnerCan(t.runner, rv.Capability_CAPABILITY_SERVICE_RPC_TABLES) {
		return nil, apis.NewApiError(503, "Rebuild and restart the runner to enable operation tables.", nil)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	response, err := p.callServiceRPC(ctx, t, rv.ServiceRPCMethod_SERVICE_RPC_TABLE_READ, "", nil, d.Hash(), nil, &rv.ServiceRPCRequest{Table: key, TableQuery: q.Proto()})
	if err != nil {
		return nil, serviceRPCReadError(err, "The operation table could not be read.")
	}
	result := api.RPCTableReadFromProto(response.TableRead)
	if result.Validate(d.Tables[key], q) != nil {
		return nil, apis.NewBadRequestError("The runtime returned an invalid table response.", nil)
	}
	return result, nil
}
func (p *Platform) readServiceOperationTable(e *core.RequestEvent) error {
	t, err := p.operationTarget(e, "readers")
	if err != nil {
		return err
	}
	var body struct {
		RuntimeVersion string            `json:"runtime_version"`
		DescriptorHash string            `json:"descriptor_hash"`
		Query          api.RPCTableQuery `json:"query"`
	}
	raw, err := io.ReadAll(io.LimitReader(e.Request.Body, api.RPCMaxBytes+1))
	if err != nil || api.DecodeRPC(raw, &body) != nil {
		return apis.NewBadRequestError("Invalid table request.", nil)
	}
	d, err := p.operationDescriptor(e.Request.Context(), t)
	if err != nil {
		return err
	}
	if body.RuntimeVersion != t.version.Id || body.DescriptorHash != d.Hash() {
		return apis.NewApiError(409, "Operations changed. Refresh the table.", nil)
	}
	rows, err := p.readOperationTable(e.Request.Context(), t, d, e.Request.PathValue("table"), body.Query)
	if err != nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(200, rows)
}
func (p *Platform) resolveServiceInvocation(ctx context.Context, t *rpcTarget, d *api.RPCDescriptor, key string, c *api.RPCInvocationContext, values map[string]any) (map[string]any, error) {
	if _, err := d.ContextAction(key, c); err != nil {
		return nil, apis.NewBadRequestError("A valid declared table action context is required.", nil)
	}
	var row *api.RPCTableRow
	if c != nil {
		if !p.runnerCan(t.runner, rv.Capability_CAPABILITY_SERVICE_RPC_TABLES) {
			return nil, apis.NewApiError(503, "Rebuild and restart the runner to enable table actions.", nil)
		}
		if c.RowKey != "" {
			rows, err := p.readOperationTable(ctx, t, d, c.Table, api.RPCTableQuery{RowKey: c.RowKey})
			if err != nil {
				return nil, err
			}
			if len(rows.Rows) == 1 {
				row = rows.Rows[0]
			}
		}
	}
	merged, err := d.ResolveValues(key, c, values, row)
	if err != nil {
		if c == nil {
			return nil, apis.NewBadRequestError("Check the submitted fields.", nil)
		}
		return nil, apis.NewApiError(409, "The table row or operation fields changed. Refresh the table and reopen the form.", nil)
	}
	return merged, nil
}
