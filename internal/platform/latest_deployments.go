package platform

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// latestDeployments is a summary, not deployment history: one row per service.
func (p *Platform) latestDeployments(e *core.RequestEvent) error {
	ns, err := e.App.FindRecordById("namespaces", e.Request.PathValue("id"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "readers") {
		return e.NotFoundError("Namespace not found.", nil)
	}
	sourceOnly := e.Request.URL.Query().Get("source_only") == "true"
	var rows []struct {
		ID      string `db:"id" json:"id"`
		Service string `db:"service" json:"service"`
		// The name saves clients a lookup per row.
		ServiceName string `db:"service_name" json:"service_name"`
		Release     string `db:"release" json:"release"`
		Kind        string `db:"kind" json:"kind"`
		Status      string `db:"status" json:"status"`
		Created     string `db:"created" json:"created"`
		CommitSHA   string `db:"commit_sha" json:"commit_sha"`
	}
	err = e.App.DB().NewQuery(`SELECT d.id,d.service,COALESCE(s.name,'') AS service_name,d.release,d.kind,d.status,d.created,COALESCE(r.commit_sha,'') AS commit_sha
 FROM (SELECT *, ROW_NUMBER() OVER (PARTITION BY service ORDER BY created DESC,id DESC) AS position
 FROM deployments WHERE namespace = {:ns} AND ({:source} = false OR kind != 'env_change')) d
 LEFT JOIN releases r ON r.id = d.release LEFT JOIN services s ON s.id = d.service WHERE d.position = 1 ORDER BY d.created DESC,d.id DESC`).Bind(dbx.Params{"ns": ns.Id, "source": sourceOnly}).All(&rows)
	if err != nil {
		return err
	}
	// Always return an array, including namespaces with no deployments.
	if rows == nil {
		return e.JSON(200, []any{})
	}
	return e.JSON(200, rows)
}
