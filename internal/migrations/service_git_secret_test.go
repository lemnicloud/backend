package migrations

import (
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"

	"angelcloud/backend/internal/platformkey"
)

func TestServiceGitSecretMovesURLCredentials(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	services, _ := app.FindCollectionByNameOrId("services")
	services.Fields.RemoveByName("git_secret")
	if err := app.Save(services); err != nil {
		t.Fatal(err)
	}
	const ns = "namespaceaaaaaa"
	wrapped, _ := platformkey.NewNamespaceKey(app.DataDir(), ns)
	if _, err := app.DB().Insert("namespaces", dbx.Params{"id": ns, "slug": "a", "logs_account_id": 1000, "encryption_key": wrapped}).Execute(); err != nil {
		t.Fatal(err)
	}
	aead, _ := platformkey.DataCipher(app.DataDir(), ns, wrapped)
	urls := map[string]string{
		"serviceaaaaaaaa": "https://erin:ghp_token@git.example.com/a/b.git",
		"servicebbbbbbbb": "https://git.example.com/public.git",
	}
	for id, u := range urls {
		sealed, _ := platformkey.SealField(aead, ns, "services", id, "repo_url", u)
		if _, err := app.DB().Insert("services", dbx.Params{"id": id, "namespace": ns, "name": "app-" + id[7:8], "repo_url_sealed": sealed}).Execute(); err != nil {
			t.Fatal(err)
		}
	}

	if err := app.RunInTransaction(serviceGitSecret); err != nil {
		t.Fatal(err)
	}

	var row struct {
		Sealed string `db:"repo_url_sealed"`
		Secret string `db:"git_secret"`
	}
	_ = app.DB().Select("repo_url_sealed", "git_secret").From("services").Where(dbx.HashExp{"id": "serviceaaaaaaaa"}).One(&row)
	if got, _ := platformkey.OpenField(aead, ns, "services", "serviceaaaaaaaa", "repo_url", row.Sealed); got != "https://git.example.com/a/b.git" || row.Secret == "" {
		t.Fatalf("url %q, secret %q", got, row.Secret)
	}
	var secret struct {
		Name     string `db:"name"`
		Kind     string `db:"kind"`
		Username string `db:"username"`
		Password string `db:"password_sealed"`
	}
	_ = app.DB().Select("name", "kind", "username", "password_sealed").From("secrets").Where(dbx.HashExp{"id": row.Secret}).One(&secret)
	password, err := platformkey.OpenField(aead, ns, "secrets", row.Secret, "password", secret.Password)
	if err != nil || password != "ghp_token" || secret.Username != "erin" || secret.Kind != "git_https" || secret.Name != "app-a repository" {
		t.Fatalf("secret = %+v, password %q, %v", secret, password, err)
	}
	_ = app.DB().Select("repo_url_sealed", "git_secret").From("services").Where(dbx.HashExp{"id": "servicebbbbbbbb"}).One(&row)
	if row.Secret != "" {
		t.Fatal("a public repository got a secret")
	}
}
