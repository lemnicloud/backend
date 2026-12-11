package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A branch and a tag can share a name, so a GitHub push must know which one a service follows.
// git_resolved_ref is the full ref (refs/heads/X or refs/tags/X) the backend found for the
// service's ref; it is trusted only while its short name still equals ref. Existing services
// start empty and are resolved on GitHub by the backend. A delivery records which kind of ref
// was pushed. See docs/github.md.
func init() {
	m.Register(githubRefKindUp, githubRefKindDown)
}

func githubRefKindUp(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.Add(&core.TextField{Name: "git_resolved_ref", Hidden: true, Max: 300})
	if err := app.Save(services); err != nil {
		return err
	}
	deliveries, err := app.FindCollectionByNameOrId("github_deliveries")
	if err != nil {
		return err
	}
	deliveries.Fields.Add(&core.SelectField{Name: "ref_kind", MaxSelect: 1, Values: []string{"branch", "tag"}})
	return app.Save(deliveries)
}

func githubRefKindDown(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.RemoveByName("git_resolved_ref")
	if err := app.Save(services); err != nil {
		return err
	}
	deliveries, err := app.FindCollectionByNameOrId("github_deliveries")
	if err != nil {
		return err
	}
	deliveries.Fields.RemoveByName("ref_kind")
	return app.Save(deliveries)
}
