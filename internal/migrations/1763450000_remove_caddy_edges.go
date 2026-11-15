package migrations

import (
	"encoding/json"
	"fmt"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"strings"
)

func init() { m.Register(removeCaddyEdges, nil) }
func removeCaddyEdges(app core.App) error {
	col, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		return err
	}
	rows, err := app.FindAllRecords("edges")
	if err != nil {
		return err
	}
	type settings struct{ id, certificate, key, provider, env string }
	var values []settings
	for _, r := range rows {
		var dns struct {
			Name  string `json:"name"`
			Token string `json:"api_token"`
		}
		_ = json.Unmarshal([]byte(r.GetString("tls_dns_provider")), &dns)
		if dns.Name != "" && dns.Name != "cloudflare" {
			return fmt.Errorf("edge %s: unsupported DNS provider; configure it before migration", r.Id)
		}
		env := ""
		if dns.Name != "" {
			if !strings.HasPrefix(dns.Token, "{env.") || !strings.HasSuffix(dns.Token, "}") {
				return fmt.Errorf("edge %s: DNS credentials must reference the backend environment", r.Id)
			}
			env = strings.TrimSuffix(strings.TrimPrefix(dns.Token, "{env."), "}")
		}
		values = append(values, settings{r.Id, r.GetString("tls_certificate"), r.GetString("tls_key"), dns.Name, env})
	}
	col.Fields.Add(&core.TextField{Name: "certificate_file", Max: 4096}, &core.TextField{Name: "private_key_file", Max: 4096}, &core.SelectField{Name: "dns_provider", Values: []string{"cloudflare"}, MaxSelect: 1}, &core.TextField{Name: "dns_token_env", Max: 255})
	for _, name := range []string{"driver", "admin_url", "admin_block", "caddy_apps", "applied_revision", "server_cert_fingerprint", "client_key_ref", "tls_certificate", "tls_key", "tls_dns_provider"} {
		col.Fields.RemoveByName(name)
	}
	if err = app.Save(col); err != nil {
		return err
	}
	for _, v := range values {
		r, e := app.FindRecordById("edges", v.id)
		if e != nil {
			return e
		}
		r.Set("certificate_file", v.certificate)
		r.Set("private_key_file", v.key)
		r.Set("dns_provider", v.provider)
		r.Set("dns_token_env", v.env)
		if e = app.Save(r); e != nil {
			return e
		}
	}
	return nil
}
