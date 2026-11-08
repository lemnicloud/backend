package platform

import (
	"net/http"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// deployedSource returns the editor snapshot used by the service's current release. Release
// source_code is hidden from collection responses so it isn't repeated in deployment lists;
// this narrow endpoint exposes only one authorized service's active snapshot for comparison.
func (p *Platform) deployedSource(e *core.RequestEvent) error {
	svc, err := domainService(e, "readers")
	if err != nil {
		return err
	}
	if svc.GetString("source_filename") == "" {
		return e.NotFoundError("Editor source not found.", nil)
	}
	out := map[string]any{"release": "", "version": 0, "source_filename": "", "source_code": ""}
	releaseID := svc.GetString("release")
	if releaseID == "" {
		return e.JSON(http.StatusOK, out)
	}
	rel, err := e.App.FindRecordById("releases", releaseID)
	if err != nil || rel.GetString("service") != svc.Id {
		return e.NotFoundError("Release not found.", nil)
	}
	out["release"] = rel.Id
	out["version"] = rel.GetInt("version")
	out["source_filename"] = rel.GetString("source_filename")
	// An environment release runs the code of the release it was copied from.
	source := rel
	if tree := releaseTree(rel); tree != "" && tree != rel.Id {
		if rel, err := e.App.FindRecordById("releases", tree); err == nil {
			source = rel
		}
	}
	code, err := sealedValue(e.App, source, "source_code")
	if err != nil {
		return err
	}
	out["source_code"] = code
	return e.JSON(http.StatusOK, out)
}
