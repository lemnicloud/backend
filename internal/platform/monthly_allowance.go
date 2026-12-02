package platform

import (
	"database/sql"
	"errors"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

const monthlyAllowanceKey = "namespaces.monthly_allowance_credit"

func resetMonthlyAllowances(app core.App) error {
	allowance, _ := configNumber(app, monthlyAllowanceKey)
	namespaces, err := app.FindRecordsByFilter("namespaces",
		"kind != 'system' && (allowance_credit > 0 || monthly_allowance_credit > 0 || (monthly_allowance_credit = 0 && {:allowance} > 0))",
		"", 0, 0, dbx.Params{"allowance": allowance})
	if err != nil {
		return err
	}
	for _, ns := range namespaces {
		if err := app.RunInTransaction(func(tx core.App) error {
			fresh, err := tx.FindRecordById("namespaces", ns.Id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if !resetMonthlyAllowance(fresh, allowance) {
				return nil
			}
			return tx.Save(fresh)
		}); err != nil {
			return err
		}
	}
	return nil
}

func resetMonthlyAllowance(ns *core.Record, defaultAllowance float64) bool {
	if ns.GetString("kind") == "system" {
		return false
	}
	amount := ns.GetFloat("monthly_allowance_credit")
	if amount == 0 {
		amount = defaultAllowance
	}
	amount = max(amount, 0)
	// Settle outstanding usage before making the rest of the grant spendable.
	credits := ns.GetFloat("credits")
	covered := min(amount, max(-credits, 0))
	remaining := amount - covered
	if covered == 0 && ns.GetFloat("allowance_credit") == remaining {
		return false
	}
	ns.Set("credits", credits+covered)
	ns.Set("allowance_credit", remaining)
	return true
}

func availableCredits(ns *core.Record) float64 {
	return ns.GetFloat("credits") + ns.GetFloat("allowance_credit")
}

func debitNamespaceCredits(ns *core.Record, cost float64) {
	fromAllowance := min(cost, ns.GetFloat("allowance_credit"))
	ns.Set("allowance_credit", ns.GetFloat("allowance_credit")-fromAllowance)
	ns.Set("credits", ns.GetFloat("credits")-(cost-fromAllowance))
}
