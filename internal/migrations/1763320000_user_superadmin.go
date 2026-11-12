package migrations

import (
	"regexp"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() { m.Register(userSuperadminUp, userSuperadminDown) }

func userSuperadminUp(app core.App) error {
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	users.Fields.Add(&core.BoolField{Name: "superadmin"})
	if err := app.Save(users); err != nil {
		return err
	}
	return superadminNamespaceRules(app, true)
}

func userSuperadminDown(app core.App) error {
	if err := superadminNamespaceRules(app, false); err != nil {
		return err
	}
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	users.Fields.RemoveByName("superadmin")
	return app.Save(users)
}

// Replace only membership predicates, preserving constraints such as shared-only
// membership changes and immutable namespace identity. Locked rules stay locked.
func superadminNamespaceRules(app core.App, up bool) error {
	collections, err := app.FindAllCollections()
	if err != nil {
		return err
	}
	membership := regexp.MustCompile(`(?:namespace\.)?(?:readers|writers|admins)\.id \?= @request\.auth\.id`)
	const grant = `(@request.auth.collectionName = "users" && @request.auth.superadmin = true)`
	for _, c := range collections {
		changed := false
		for _, rule := range []**string{&c.ListRule, &c.ViewRule, &c.CreateRule, &c.UpdateRule, &c.DeleteRule} {
			if *rule == nil {
				continue
			}
			previous := **rule
			next := previous
			if up {
				next = membership.ReplaceAllStringFunc(previous, func(predicate string) string { return "(" + predicate + " || " + grant + ")" })
			} else {
				for _, predicate := range membership.FindAllString(previous, -1) {
					next = strings.ReplaceAll(next, "("+predicate+" || "+grant+")", predicate)
				}
			}
			if next != previous {
				*rule = &next
				changed = true
			}
		}
		if changed {
			if err := app.Save(c); err != nil {
				return err
			}
		}
	}
	return nil
}
