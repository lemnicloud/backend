package platform

import "ganigeorgiev.com/pocketbase/pocketbase/core"

// bindServiceLabels adds the runtime and tier names beside their record IDs in every
// service the API returns, so clients needn't look the names up.
func (p *Platform) bindServiceLabels() {
	p.app.OnRecordEnrich("services").BindFunc(func(e *core.RecordEnrichEvent) error {
		e.Record.WithCustomData(true)
		e.Record.SetRaw("runtime_name", relationName(e.App, "runtimes", e.Record.GetString("runtime")))
		e.Record.SetRaw("tier_name", relationName(e.App, "tiers", e.Record.GetString("tier")))
		return e.Next()
	})
}

func relationName(app core.App, collection, id string) string {
	if id == "" {
		return ""
	}
	r, err := app.FindRecordById(collection, id)
	if err != nil {
		return ""
	}
	return r.GetString("name")
}
