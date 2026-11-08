package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// The 37-character limit on service names fit the old <name>--<slug> hostname in one label.
// Hostnames are <name>.<slug>.<domain> now, so a name can be a whole label: 63 characters.
// A service is still named with at most 50 (ServiceNameMax, checked by a hook), so a branch,
// named <parent>-<suffix>, has room after its parent's name.
func init() {
	m.Register(func(app core.App) error {
		return setTextLimit(app, "services", "name", `^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`, 63)
	}, func(app core.App) error {
		return setTextLimit(app, "services", "name", `^[a-z0-9][a-z0-9-]{1,35}[a-z0-9]$`, 37)
	})
}
