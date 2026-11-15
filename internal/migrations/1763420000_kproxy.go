package migrations

import (
	"angelcloud/backend/internal/platformkey"
	"fmt"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"strings"
)

func init() { m.Register(kproxyUp, nil) }

// Certificate ciphertext is tied to namespace, domain and field. The migration is
// transactional; unreadable legacy material aborts without replacing any value.
func kproxyUp(app core.App) error {
	edges, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		return err
	}
	edges.Fields.Add(&core.SelectField{Name: "driver", Values: []string{"caddy", "kproxy"}, MaxSelect: 1}, &core.TextField{Name: "token_hash", Hidden: true, Max: 64}, &core.TextField{Name: "applied_config", Max: 64}, &core.JSONField{Name: "trusted_proxy_cidrs"}, &core.JSONField{Name: "client_ip_headers"})
	if f, ok := edges.Fields.GetByName("admin_url").(*core.URLField); ok {
		f.Required = false
	}
	if err = app.Save(edges); err != nil {
		return err
	}
	assets := core.NewBaseCollection("kproxy_assets")
	assets.Fields.Add(&core.TextField{Name: "scope", Required: true}, &core.TextField{Name: "path", Required: true}, &core.TextField{Name: "ciphertext", Hidden: true, Required: true, Max: 4194304}, &core.DateField{Name: "modified"}, &core.NumberField{Name: "size", OnlyInt: true})
	assets.AddIndex("idx_kproxy_asset", true, "scope, path", "")
	if err = app.Save(assets); err != nil {
		return err
	}
	return migrateNamespaceCertificates(app)
}

func migrateNamespaceCertificates(app core.App) error {
	domains, err := app.FindAllRecords("domains")
	if err != nil {
		return err
	}
	for _, d := range domains {
		old := d.GetString("certificate_key_encrypted")
		if old == "" || strings.HasPrefix(old, "ns1:") {
			continue
		}
		svc, err := app.FindRecordById("services", d.GetString("service"))
		if err != nil {
			return err
		}
		ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
		if err != nil {
			return err
		}
		from, err := platformkey.AEAD(app.DataDir(), platformkey.DomainCertificates)
		if err != nil {
			return err
		}
		key, err := platformkey.Open(from, old, []byte(d.Id))
		if err != nil {
			return fmt.Errorf("domain %s certificate migration: %w", d.Id, err)
		}
		to, err := platformkey.CertificateCipher(app.DataDir(), ns.Id, ns.GetString("encryption_key"))
		if err != nil {
			return err
		}
		for field, value := range map[string]string{"certificate_key_encrypted": string(key), "certificate_pem": d.GetString("certificate_pem")} {
			sealed, err := platformkey.SealField(to, ns.Id, "domains", d.Id, field, value)
			if err != nil {
				return err
			}
			d.Set(field, "ns1:"+sealed)
		}
		if err = app.Save(d); err != nil {
			return err
		}
	}
	return nil
}
