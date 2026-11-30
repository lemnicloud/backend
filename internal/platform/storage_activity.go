package platform

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"google.golang.org/grpc/metadata"
)

type storageActivity struct {
	RequestID      string `json:"request_id"`
	NamespaceID    string `json:"namespace_id"`
	VolumeID       string `json:"volume_id"`
	AccessKeyID    string `json:"access_key_id"`
	Action         string `json:"action"`
	Key            string `json:"key"`
	AcceptedUnixMs int64  `json:"accepted_unix_ms"`
}

var storageActions = map[string]string{"s3.object_written": "PUT", "s3.object_copied": "PUT", "s3.object_deleted": "DELETE", "s3.objects_deleted": "POST", "s3.upload_completed": "POST", "s3.upload_aborted": "DELETE"}

func (p *Platform) bindStorageActivity() {
	p.app.OnRecordDeleteExecute("volumes", "secrets").BindFunc(func(e *core.RecordEvent) error {
		// Earlier migrations may delete records before this feature's private table exists.
		runners, err := e.App.FindCollectionByNameOrId("runners")
		if err != nil || runners.Fields.GetByName("storage_session") == nil {
			return e.Next()
		}
		kind, lookup := "volume", e.Record.Id
		if e.Record.Collection().Name == "secrets" {
			if e.Record.GetString("kind") != "s3" {
				return e.Next()
			}
			kind = "credential"
			lookup = e.Record.GetString("access_key_id")
		}
		_, err = e.App.DB().NewQuery("INSERT OR REPLACE INTO s3_activity_resources(kind,lookup_key,namespace,record_id,name) VALUES ({:kind},{:lookup},{:ns},{:id},{:name})").Bind(dbx.Params{"kind": kind, "lookup": lookup, "ns": e.Record.GetString("namespace"), "id": e.Record.Id, "name": activityLabel(e.Record)}).Execute()
		if err != nil {
			return err
		}
		return e.Next()
	})
	p.app.OnRecordAfterDeleteSuccess("namespaces").BindFunc(func(e *core.RecordEvent) error {
		runners, err := e.App.FindCollectionByNameOrId("runners")
		if err != nil || runners.Fields.GetByName("storage_session") == nil {
			return e.Next()
		}
		_, err = e.App.DB().NewQuery("DELETE FROM s3_activity_resources WHERE namespace={:ns}").Bind(dbx.Params{"ns": e.Record.Id}).Execute()
		if err != nil {
			return err
		}
		return e.Next()
	})
	p.app.OnServe().BindFunc(func(e *core.ServeEvent) error {
		// These handlers authenticate with edge tokens instead of PocketBase tokens.
		r := newRoutes(e)
		r.POST("/internal/storage/activity", p.ingestStorageActivity, publicAccess()).
			Unbind(apis.DefaultRejectUnknownTokenMiddlewareId).
			Bind(apis.BodyLimit(8192))
		r.POST("/internal/storage/activity/batch", p.ingestStorageActivityBatch, publicAccess()).
			Unbind(apis.DefaultRejectUnknownTokenMiddlewareId).
			Bind(apis.BodyLimit(maxStorageActivityBatch*8192 + 1024))
		return e.Next()
	})
}
func storageActivityResource(app core.App, kind, key string) (ns, id, name string, err error) {
	var r *core.Record
	if kind == "volume" {
		r, err = app.FindRecordById("volumes", key)
	} else {
		r, err = app.FindFirstRecordByFilter("secrets", "kind='s3' && access_key_id={:key}", dbx.Params{"key": key})
	}
	if err == nil {
		return r.GetString("namespace"), r.Id, activityLabel(r), nil
	}
	var row struct {
		Namespace string `db:"namespace"`
		ID        string `db:"record_id"`
		Name      string `db:"name"`
	}
	err = app.DB().NewQuery("SELECT namespace,record_id,name FROM s3_activity_resources WHERE kind={:kind} AND lookup_key={:key}").Bind(dbx.Params{"kind": kind, "key": key}).One(&row)
	return row.Namespace, row.ID, row.Name, err
}

// storageActivityEdge authenticates the collector's request as its edge.
func (p *Platform) storageActivityEdge(e *core.RequestEvent) (*core.Record, error) {
	ctx := metadata.NewIncomingContext(e.Request.Context(), metadata.Pairs("authorization", e.Request.Header.Get("Authorization")))
	return (&edgeServer{p: p}).authenticate(ctx, e.Request.Header.Get("X-Edge-Id"))
}

func (p *Platform) ingestStorageActivity(e *core.RequestEvent) error {
	edge, err := p.storageActivityEdge(e)
	if err != nil {
		return e.UnauthorizedError("Edge authentication required.", nil)
	}
	var in storageActivity
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 8193))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return e.BadRequestError("Invalid activity record.", nil)
	}
	switch code, message := recordStorageActivity(e.App, edge, in); code {
	case http.StatusNoContent:
		return e.NoContent(http.StatusNoContent)
	case http.StatusBadRequest:
		return e.BadRequestError(message, nil)
	case http.StatusForbidden:
		return e.ForbiddenError(message, nil)
	default:
		return e.Error(code, message, nil)
	}
}

// maxStorageActivityBatch is the most records the collector sends in one request.
const maxStorageActivityBatch = 100

// ingestStorageActivityBatch records up to 100 activity records in one transaction and
// answers each with the status the single endpoint would give. A record that can't be
// stored yet (503) fails the whole batch, which the collector sends again; records are
// keyed by edge and request id, so a resent record isn't stored twice.
func (p *Platform) ingestStorageActivityBatch(e *core.RequestEvent) error {
	edge, err := p.storageActivityEdge(e)
	if err != nil {
		return e.UnauthorizedError("Edge authentication required.", nil)
	}
	var in struct {
		Records []json.RawMessage `json:"records"`
	}
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, maxStorageActivityBatch*8192+1024+1))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(&struct{}{}) != io.EOF || len(in.Records) == 0 || len(in.Records) > maxStorageActivityBatch {
		return e.BadRequestError("Invalid activity batch.", nil)
	}
	statuses := make([]int, len(in.Records))
	err = e.App.RunInTransaction(func(tx core.App) error {
		for i, raw := range in.Records {
			var record storageActivity
			d := json.NewDecoder(strings.NewReader(string(raw)))
			d.DisallowUnknownFields()
			if len(raw) > 8192 || d.Decode(&record) != nil || d.Decode(&struct{}{}) != io.EOF {
				statuses[i] = http.StatusBadRequest
				continue
			}
			code, _ := recordStorageActivity(tx, edge, record)
			if code == http.StatusServiceUnavailable {
				return errStorageActivityUnavailable
			}
			statuses[i] = code
		}
		return nil
	})
	if err != nil {
		return e.Error(http.StatusServiceUnavailable, "Activity storage unavailable.", nil)
	}
	return e.JSON(http.StatusOK, map[string]any{"statuses": statuses})
}

var errStorageActivityUnavailable = errors.New("activity storage unavailable")

// recordStorageActivity checks and stores one record. It answers 204 when stored or no
// longer relevant (namespace gone), 400 or 403 when the record is invalid for good, and
// 503 when it can't be stored yet.
func recordStorageActivity(app core.App, edge *core.Record, in storageActivity) (int, string) {
	method, ok := storageActions[in.Action]
	if !ok || in.NamespaceID == "" || len(in.NamespaceID) > 64 || in.VolumeID == "" || len(in.VolumeID) > 64 || in.AccessKeyID == "" || len(in.AccessKeyID) > 128 || len(in.RequestID) != 32 || strings.Trim(in.RequestID, "0123456789abcdef") != "" || len(in.Key) > 4096 || in.AcceptedUnixMs <= 0 || in.AcceptedUnixMs > time.Now().Add(5*time.Minute).UnixMilli() {
		return http.StatusBadRequest, "Invalid activity record."
	}
	if _, err := app.FindRecordById("namespaces", in.NamespaceID); err != nil {
		return http.StatusNoContent, ""
	}
	ns, volumeID, volumeName, err := storageActivityResource(app, "volume", in.VolumeID)
	if err != nil {
		return http.StatusServiceUnavailable, "Activity resource unavailable."
	}
	actorNS, actorID, actorName, err := storageActivityResource(app, "credential", in.AccessKeyID)
	if err != nil {
		return http.StatusServiceUnavailable, "Activity credential unavailable."
	}
	if ns != in.NamespaceID || ns != actorNS {
		return http.StatusForbidden, "Activity namespace mismatch."
	}
	if _, err = app.FindRecordById("namespaces", ns); err != nil {
		return http.StatusNoContent, ""
	}
	err = writeActivity(app, activityEvent{Namespace: ns, RequestID: in.RequestID, OperationKey: "direct-s3:" + edge.Id + ":" + in.RequestID, Action: in.Action, Source: "s3", ActorKind: "s3_key", ActorID: actorID, ActorLabel: actorName, ResourceType: "volume", ResourceID: volumeID, ResourceName: volumeName, Result: "accepted", Method: method, Route: "S3 direct operation", Details: map[string]any{"key": activityText(in.Key), "accepted_at": time.UnixMilli(in.AcceptedUnixMs).UTC().Format(time.RFC3339Nano)}})
	if err != nil {
		return http.StatusServiceUnavailable, "Activity storage unavailable."
	}
	return http.StatusNoContent, ""
}
