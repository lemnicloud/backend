package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Deployments get a "building" status between checking out and rolling out, so they
// move in step with their release.
func init() {
	m.Register(deploymentBuildingUp, deploymentBuildingDown)
}

func setDeploymentStatuses(app core.App, values []string) error {
	deployments, err := app.FindCollectionByNameOrId("deployments")
	if err != nil {
		return err
	}
	if f, ok := deployments.Fields.GetByName("status").(*core.SelectField); ok {
		f.Values = values
	}
	return app.Save(deployments)
}

func deploymentBuildingUp(app core.App) error {
	return setDeploymentStatuses(app, []string{"pending", "checking_out", "building", "rolling_out", "succeeded", "failed"})
}

func deploymentBuildingDown(app core.App) error {
	return setDeploymentStatuses(app, []string{"pending", "checking_out", "rolling_out", "succeeded", "failed"})
}
