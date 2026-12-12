package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Pages share volumes: several pages may serve one volume, each from its own root folder,
// so the unique index on pages.volume becomes a plain one. Down fails while a volume
// serves more than one page, because the unique index can't be rebuilt then.
func init() {
	m.Register(func(app core.App) error {
		pages, err := app.FindCollectionByNameOrId("pages")
		if err != nil {
			return err
		}
		pages.RemoveIndex("idx_pages_volume")
		pages.AddIndex("idx_pages_volume", false, "volume", "volume != ''")
		return app.Save(pages)
	}, func(app core.App) error {
		pages, err := app.FindCollectionByNameOrId("pages")
		if err != nil {
			return err
		}
		pages.RemoveIndex("idx_pages_volume")
		pages.AddIndex("idx_pages_volume", true, "volume", "volume != ''")
		return app.Save(pages)
	})
}
