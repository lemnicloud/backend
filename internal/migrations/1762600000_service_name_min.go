package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Service names are at least 3 characters. A web service's hostname label is
// <name>--<slug>; with a 2-character name the "--" is the label's 3rd and 4th
// characters, which DNS reserves for internationalized names ("xn--"). Let's
// Encrypt and strict IDNA libraries refuse such labels.
func init() {
	m.Register(serviceNameMinUp, serviceNameMinDown)
}

func serviceNameMinUp(app core.App) error {
	return setTextLimit(app, "services", "name", `^[a-z0-9][a-z0-9-]{1,35}[a-z0-9]$`, 37)
}

func serviceNameMinDown(app core.App) error {
	return setTextLimit(app, "services", "name", `^[a-z0-9]([a-z0-9-]{0,35}[a-z0-9])?$`, 37)
}
