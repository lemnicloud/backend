package migrations

import (
	"fmt"
	"net/url"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/internal/platformkey"
)

// A service points at a Git secret for its repository. Credentials already inside a repository
// URL move into a new Git over HTTPS secret, named after the service, and leave the URL.
func init() {
	m.Register(serviceGitSecret, nil)
}

func serviceGitSecret(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	secrets, err := app.FindCollectionByNameOrId("secrets")
	if err != nil {
		return err
	}
	// Deleting a secret leaves its services without one: their next checkout says why.
	services.Fields.Add(&core.RelationField{Name: "git_secret", CollectionId: secrets.Id, MaxSelect: 1})
	if err := app.Save(services); err != nil {
		return err
	}

	var rows []struct {
		ID        string `db:"id"`
		Namespace string `db:"namespace"`
		Name      string `db:"name"`
		Sealed    string `db:"repo_url_sealed"`
	}
	if err := app.DB().Select("id", "namespace", "name", "repo_url_sealed").From("services").Where(dbx.NewExp("repo_url_sealed != ''")).All(&rows); err != nil {
		return err
	}
	for _, row := range rows {
		var wrapped string
		if err := app.DB().Select("encryption_key").From("namespaces").Where(dbx.HashExp{"id": row.Namespace}).Row(&wrapped); err != nil {
			return fmt.Errorf("service %s: namespace %q: %w", row.ID, row.Namespace, err)
		}
		aead, err := platformkey.DataCipher(app.DataDir(), row.Namespace, wrapped)
		if err != nil {
			return err
		}
		repoURL, err := platformkey.OpenField(aead, row.Namespace, "services", row.ID, "repo_url", row.Sealed)
		if err != nil {
			return fmt.Errorf("service %s: %w", row.ID, err)
		}
		u, err := url.Parse(repoURL)
		if err != nil || u.Scheme != "https" || u.User == nil {
			continue
		}
		username := u.User.Username()
		password, _ := u.User.Password()
		u.User = nil
		secretID := core.GenerateDefaultRandomId()
		name := row.Name + " repository"
		for n := 2; secretNameUsed(app, row.Namespace, name); n++ {
			name = fmt.Sprintf("%s repository %d", row.Name, n)
		}
		sealedPassword, err := platformkey.SealField(aead, row.Namespace, "secrets", secretID, "password", password)
		if err != nil {
			return err
		}
		if strings.ContainsAny(username, ":@/") {
			username = ""
		}
		_, err = app.DB().Insert("secrets", dbx.Params{
			"id": secretID, "namespace": row.Namespace, "name": name, "kind": "git_https",
			"username": username, "password_sealed": sealedPassword,
			"created": types.NowDateTime().String(), "updated": types.NowDateTime().String(),
		}).Execute()
		if err != nil {
			return err
		}
		sealedURL, err := platformkey.SealField(aead, row.Namespace, "services", row.ID, "repo_url", u.String())
		if err != nil {
			return err
		}
		_, err = app.DB().Update("services", dbx.Params{"repo_url_sealed": sealedURL, "git_secret": secretID}, dbx.HashExp{"id": row.ID}).Execute()
		if err != nil {
			return err
		}
	}
	return nil
}

func secretNameUsed(app core.App, namespace, name string) bool {
	var n int
	_ = app.DB().NewQuery(`SELECT COUNT(*) FROM secrets WHERE namespace = {:ns} AND name = {:name} COLLATE NOCASE`).
		Bind(dbx.Params{"ns": namespace, "name": name}).Row(&n)
	return n > 0
}
