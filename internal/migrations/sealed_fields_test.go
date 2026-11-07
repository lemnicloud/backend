package migrations

import (
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"

	"angelcloud/backend/internal/platformkey"
)

func TestSealFieldsUp(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	// Put the three tables back as they were.
	for name, fields := range map[string][]string{"services": {"repo_url", "source_code"}, "releases": {"source_code"}, "storage_keys": {"secret"}} {
		col, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range fields {
			col.Fields.RemoveByName(f + "_sealed")
			col.Fields.Add(&core.TextField{Name: f})
		}
		if err := app.Save(col); err != nil {
			t.Fatal(err)
		}
	}
	const ns = "namespaceaaaaaa"
	wrapped, err := platformkey.NewNamespaceKey(app.DataDir(), ns)
	if err != nil {
		t.Fatal(err)
	}
	insert := func(table string, row dbx.Params) {
		t.Helper()
		if _, err := app.DB().Insert(table, row).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	insert("namespaces", dbx.Params{"id": ns, "slug": "a", "logs_account_id": 1000, "encryption_key": wrapped})
	const url = "https://user:tok3n-value@git.example.com/a.git"
	insert("services", dbx.Params{"id": "serviceaaaaaaaa", "namespace": ns, "name": "a", "repo_url": url})
	insert("services", dbx.Params{"id": "servicebbbbbbbb", "namespace": ns, "name": "b", "source_code": "print(1)"})
	insert("releases", dbx.Params{"id": "releaseaaaaaaaa", "namespace": ns, "source_code": "print(0)"})
	insert("storage_keys", dbx.Params{"id": "keyaaaaaaaaaaaa", "namespace": ns, "name": "k", "access_key_id": "acx", "secret": "s3cret-key"})

	if err := app.RunInTransaction(sealFieldsUp); err != nil {
		t.Fatal(err)
	}

	aead, err := platformkey.DataCipher(app.DataDir(), ns, wrapped)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct{ table, id, field, value string }{
		{"services", "serviceaaaaaaaa", "repo_url", url},
		{"services", "servicebbbbbbbb", "source_code", "print(1)"},
		{"services", "serviceaaaaaaaa", "source_code", ""},
		{"services", "servicebbbbbbbb", "repo_url", ""},
		{"releases", "releaseaaaaaaaa", "source_code", "print(0)"},
		{"storage_keys", "keyaaaaaaaaaaaa", "secret", "s3cret-key"},
	} {
		var sealed string
		if err := app.DB().Select(want.field + "_sealed").From(want.table).Where(dbx.HashExp{"id": want.id}).Row(&sealed); err != nil {
			t.Fatal(err)
		}
		if want.value != "" && (strings.Contains(sealed, want.value) || !strings.HasPrefix(sealed, "v1:")) {
			t.Errorf("%s.%s isn't encrypted", want.table, want.field)
		}
		got, err := platformkey.OpenField(aead, ns, want.table, want.id, want.field, sealed)
		if err != nil || got != want.value {
			t.Errorf("%s.%s = %q, %v", want.table, want.field, got, err)
		}
		col, _ := app.FindCollectionByNameOrId(want.table)
		if col.Fields.GetByName(want.field) != nil {
			t.Errorf("%s.%s plaintext column is still there", want.table, want.field)
		}
		if f := col.Fields.GetByName(want.field + "_sealed"); f == nil || !f.GetHidden() {
			t.Errorf("%s.%s_sealed isn't hidden", want.table, want.field)
		}
	}
}
