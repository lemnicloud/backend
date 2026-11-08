package migrations

import (
	"crypto/rand"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

var domainCertificateFields = []string{
	"verification_method", "verification_token", "certificate_mode", "certificate_pem", "certificate_key_encrypted",
	"certificate_fingerprint", "certificate_issuer", "certificate_names", "certificate_expires_at", "certificate_trust",
}

func init() {
	m.Register(func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("domains")
		if err != nil {
			return err
		}
		// The certificate and its encrypted key are hidden from every API response.
		c.Fields.Add(
			&core.SelectField{Name: "verification_method", MaxSelect: 1, Values: []string{"cname", "txt"}},
			&core.TextField{Name: "verification_token"},
			&core.SelectField{Name: "certificate_mode", MaxSelect: 1, Values: []string{"automatic", "uploaded"}},
			&core.TextField{Name: "certificate_pem", Hidden: true, Max: 131072},
			&core.TextField{Name: "certificate_key_encrypted", Hidden: true, Max: 262144},
			&core.TextField{Name: "certificate_fingerprint"},
			&core.TextField{Name: "certificate_issuer"},
			&core.JSONField{Name: "certificate_names"},
			&core.DateField{Name: "certificate_expires_at"},
			&core.SelectField{Name: "certificate_trust", MaxSelect: 1, Values: []string{"public", "private"}},
		)
		if err := app.Save(c); err != nil {
			return err
		}
		records, err := app.FindAllRecords("domains")
		if err != nil {
			return err
		}
		for _, r := range records {
			r.Set("verification_method", "cname")
			r.Set("verification_token", rand.Text())
			r.Set("certificate_mode", "automatic")
			if err := app.Save(r); err != nil {
				return err
			}
		}
		return nil
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("domains")
		if err != nil {
			return err
		}
		for _, name := range domainCertificateFields {
			c.Fields.RemoveByName(name)
		}
		return app.Save(c)
	})
}
