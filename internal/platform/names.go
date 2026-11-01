package platform

import (
	"slices"
	"strings"

	validation "github.com/pocketbase/ozzo-validation/v4"
	"github.com/pocketbase/pocketbase/core"
)

// Handles and namespace slugs share one name space (a personal namespace's slug is its user's handle).
var reservedSlugs = []string{"system", "admin", "api", "app", "www", "root"}

// Service names become subdomains of the services domain.
var reservedServiceNames = []string{"www", "api", "admin", "app", "status", "console"}

func reserved(name string, list []string) bool {
	return slices.Contains(list, name) || strings.HasPrefix(name, "angel")
}

func (p *Platform) bindNames() {
	check := func(field string, list []string) func(e *core.RecordEvent) error {
		return func(e *core.RecordEvent) error {
			name := e.Record.GetString(field)
			if reserved(name, list) {
				return validation.Errors{field: validation.NewError("validation_reserved_name", "This name is reserved.")}
			}
			return e.Next()
		}
	}
	p.app.OnRecordValidate("users").BindFunc(check("handle", reservedSlugs))
	p.app.OnRecordValidate("services").BindFunc(check("name", reservedServiceNames))
	p.app.OnRecordValidate("namespaces").BindFunc(func(e *core.RecordEvent) error {
		// A personal namespace's slug is its user's handle, already checked on the user.
		if e.Record.GetString("kind") == "shared" && reserved(e.Record.GetString("slug"), reservedSlugs) {
			return validation.Errors{"slug": validation.NewError("validation_reserved_name", "This name is reserved.")}
		}
		return e.Next()
	})
}
