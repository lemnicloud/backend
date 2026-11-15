package platform

import (
	"encoding/json"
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
		e.Router.POST("/internal/storage/activity", p.ingestStorageActivity).Bind(apis.BodyLimit(8192))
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
func (p *Platform) ingestStorageActivity(e *core.RequestEvent) error {
	ctx := metadata.NewIncomingContext(e.Request.Context(), metadata.Pairs("authorization", e.Request.Header.Get("Authorization")))
	edge, err := (&edgeServer{p: p}).authenticate(ctx, e.Request.Header.Get("X-Edge-Id"))
	if err != nil {
		return e.UnauthorizedError("Edge authentication required.", nil)
	}
	var in storageActivity
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 8193))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return e.BadRequestError("Invalid activity record.", nil)
	}
	method, ok := storageActions[in.Action]
	if !ok || in.NamespaceID == "" || len(in.NamespaceID) > 64 || in.VolumeID == "" || len(in.VolumeID) > 64 || in.AccessKeyID == "" || len(in.AccessKeyID) > 128 || len(in.RequestID) != 32 || strings.Trim(in.RequestID, "0123456789abcdef") != "" || len(in.Key) > 4096 || in.AcceptedUnixMs <= 0 || in.AcceptedUnixMs > time.Now().Add(5*time.Minute).UnixMilli() {
		return e.BadRequestError("Invalid activity record.", nil)
	}
	if _, err = e.App.FindRecordById("namespaces", in.NamespaceID); err != nil {
		return e.NoContent(http.StatusNoContent)
	}
	ns, volumeID, volumeName, err := storageActivityResource(e.App, "volume", in.VolumeID)
	if err != nil {
		return e.Error(503, "Activity resource unavailable.", nil)
	}
	actorNS, actorID, actorName, err := storageActivityResource(e.App, "credential", in.AccessKeyID)
	if err != nil {
		return e.Error(503, "Activity credential unavailable.", nil)
	}
	if ns != in.NamespaceID || ns != actorNS {
		return e.ForbiddenError("Activity namespace mismatch.", nil)
	}
	if _, err = e.App.FindRecordById("namespaces", ns); err != nil {
		return e.NoContent(http.StatusNoContent)
	}
	err = writeActivity(e.App, activityEvent{Namespace: ns, RequestID: in.RequestID, OperationKey: "direct-s3:" + edge.Id + ":" + in.RequestID, Action: in.Action, Source: "s3", ActorKind: "s3_key", ActorID: actorID, ActorLabel: actorName, ResourceType: "volume", ResourceID: volumeID, ResourceName: volumeName, Result: "accepted", Method: method, Route: "S3 direct operation", Details: map[string]any{"key": activityText(in.Key), "accepted_at": time.UnixMilli(in.AcceptedUnixMs).UTC().Format(time.RFC3339Nano)}})
	if err != nil {
		return e.Error(503, "Activity storage unavailable.", nil)
	}
	return e.NoContent(http.StatusNoContent)
}
