package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// S3 is off on every volume until a namespace writer enables it. Public reads
// are a second switch. Access keys live in storage_keys and are issued by the API.
func init() {
	m.Register(storageS3Up, storageS3Down)
}

func storageS3Up(app core.App) error {
	volumes, err := app.FindCollectionByNameOrId("volumes")
	if err != nil {
		return err
	}
	volumes.Fields.Add(
		&core.BoolField{Name: "s3"},
		&core.BoolField{Name: "public"},
	)
	if err := app.Save(volumes); err != nil {
		return err
	}
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	keys := core.NewBaseCollection("storage_keys")
	keys.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.TextField{Name: "name", Required: true, Max: 64},
		&core.TextField{Name: "access_key_id", Required: true, Max: 32},
		&core.TextField{Name: "secret", Required: true, Hidden: true, Max: 128},
		&core.RelationField{Name: "created_by", CollectionId: users.Id, MaxSelect: 1},
	)
	addTimestamps(keys)
	keys.AddIndex("idx_storage_keys_access_key_id", true, "access_key_id", "")
	keys.AddIndex("idx_storage_keys_namespace", false, "namespace", "")
	return app.Save(keys)
}

func storageS3Down(app core.App) error {
	if keys, err := app.FindCollectionByNameOrId("storage_keys"); err == nil {
		if err := app.Delete(keys); err != nil {
			return err
		}
	}
	volumes, err := app.FindCollectionByNameOrId("volumes")
	if err != nil {
		return err
	}
	volumes.Fields.RemoveByName("s3")
	volumes.Fields.RemoveByName("public")
	return app.Save(volumes)
}
