package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// A family's Git store is emptied and fetched again by incrementing the parent's generation.
// git_cloned_generation is the generation a runner has finished fetching. Writers cannot set either field.
func init() {
	m.Register(gitResetUp, gitResetDown)
}

func gitResetUp(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.Add(&core.NumberField{Name: "git_generation", OnlyInt: true, Min: types.Pointer(0.0)})
	services.Fields.Add(&core.NumberField{Name: "git_cloned_generation", OnlyInt: true, Min: types.Pointer(0.0)})
	return app.Save(services)
}

func gitResetDown(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.RemoveByName("git_generation")
	services.Fields.RemoveByName("git_cloned_generation")
	return app.Save(services)
}
