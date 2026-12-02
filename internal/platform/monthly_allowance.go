package platform

import (
	"database/sql"
	"errors"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

const monthlyAllowanceKey = "namespaces.monthly_allowance_credit"

func refreshMonthlyAllowances(app core.App, now time.Time) error {
	month := now.UTC().Format("2006-01")
	allowance, _ := configNumber(app, monthlyAllowanceKey)
	namespaces, err := app.FindRecordsByFilter("namespaces",
		"kind != 'system' && allowance_month < {:month} && (allowance_credit > 0 || monthly_allowance_credit > 0 || (monthly_allowance_credit = 0 && {:allowance} > 0))",
		"", 0, 0, dbx.Params{"month": month, "allowance": allowance})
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
			if !refreshMonthlyAllowance(fresh, month, allowance) {
				return nil
			}
			return tx.Save(fresh)
		}); err != nil {
			return err
		}
	}
	return nil
}

func refreshMonthlyAllowance(ns *core.Record, month string, defaultAllowance float64) bool {
	if ns.GetString("kind") == "system" || ns.GetString("allowance_month") >= month {
		return false
	}
	amount := ns.GetFloat("monthly_allowance_credit")
	if amount == 0 {
		amount = defaultAllowance
	}
	if amount <= 0 {
		if ns.GetFloat("allowance_credit") == 0 {
			return false
		}
		ns.Set("allowance_credit", 0)
		return true
	}
	// Settle outstanding usage once, before making the rest of the grant spendable.
	credits := ns.GetFloat("credits")
	if credits < 0 {
		covered := min(amount, -credits)
		ns.Set("credits", credits+covered)
		amount -= covered
	}
	ns.Set("allowance_credit", amount)
	ns.Set("allowance_month", month)
	return true
}

func availableCredits(ns *core.Record) float64 {
	return ns.GetFloat("credits") + ns.GetFloat("allowance_credit")
}

func debitNamespaceCredits(app core.App, ns *core.Record, cost float64, now time.Time) {
	month := now.UTC().Format("2006-01")
	if ns.GetString("allowance_month") < month {
		allowance, _ := configNumber(app, monthlyAllowanceKey)
		refreshMonthlyAllowance(ns, month, allowance)
	}
	fromAllowance := min(cost, ns.GetFloat("allowance_credit"))
	ns.Set("allowance_credit", ns.GetFloat("allowance_credit")-fromAllowance)
	ns.Set("credits", ns.GetFloat("credits")-(cost-fromAllowance))
}
