package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"net"
	"slices"
	"strings"
)

var (
	errNoRunner  = errors.New("no runner available")
	errNoRelease = errors.New("no ready release")
)

var (
	edgePlatformConfigKeys = []string{"storage.direct_namespaces", "edge.acme_ca", onDemandIdleTimeoutKey, onDemandWakeTimeoutKey}
	edgeConfigFields       = map[string][]string{
		"edges":          {"certificate_file", "private_key_file", "dns_provider", "dns_token_env", "acme_email", "token_hash", "trusted_proxy_cidrs", "client_ip_headers"},
		"domains":        {"service", "page", "hostname", "verified_at", "verified_target", "verification_method", "certificate_mode", "certificate_pem", "certificate_key_encrypted", "redirect_default"},
		"services":       {"namespace", "name", "type", "port", "additional_ports", "edge_configs", "tier", "ondemand", "desired_state", "cell_count", "release"},
		"edge_configs":   {"name", "config", "kind", "hidden"},
		"cells":          {"service", "desired_state", "actual_state", "ip", "ready_at", "release"},
		"namespaces":     {"slug", "logs_account_id"},
		"volumes":        {"namespace", "name", "s3", "public", "status", "runner", "desired_state"},
		"pages":          {"namespace", "name", "region", "volume", "spa", "enabled", "root"},
		"kproxy_assets":  {"scope", "path", "ciphertext"},
		"service_routes": {"service", "namespace", "path", "target", "strip_path", "exact", "target_port"},
		"runtimes":       {"client_ip_header"},
		"regions":        {"services_domain", "s3_domain", "pages_domain"},
		"runner_pools":   {"region"},
		"tiers":          {"group"},
		"tier_groups":    {"pool"},
		"runners":        {"grpc_endpoint", "storage_instance", "storage_revision", "pool"},
	}
)

func (p *Platform) bindEdges() {
	p.app.OnRecordValidate("edges").BindFunc(func(e *core.RecordEvent) error {
		provider := e.Record.GetString("dns_provider")
		if provider != "" && provider != "cloudflare" {
			return validation.Errors{"dns_provider": validation.NewError("validation_dns_provider", "Choose cloudflare or leave DNS issuance disabled.")}
		}
		if value := e.Record.GetString("dns_token_env"); value != "" && !envNameRe.MatchString(value) {
			return validation.Errors{"dns_token_env": validation.NewError("validation_env", "Enter an environment variable name.")}
		}
		// Where the backend reaches the edge's HTTPS listener: an IP address or a hostname, no port.
		if value := e.Record.GetString("private_address"); value != "" && net.ParseIP(value) == nil && !hostnameRe.MatchString(value) {
			return validation.Errors{"private_address": validation.NewError("validation_address", "Enter an IP address or a hostname, without a port.")}
		}
		return e.Next()
	})
	p.app.OnRecordValidate("edge_configs").BindFunc(func(e *core.RecordEvent) error {
		if nativeTrafficKind(e.Record.GetString("kind")) {
			if err := validateNativeTraffic(e.App, e.Record); err != nil {
				return err
			}
			return e.Next()
		}
		raw := e.Record.GetString("config")
		if err := validateEdgeConfig(raw); err != nil {
			if proxyErr := validateServiceProxy(raw); proxyErr != nil {
				return validation.Errors{"config": err}
			}
		}
		return e.Next()
	})
	// default_enabled only attaches on create. A later change of the flag leaves each service's relation as it is.
	// Hidden only keeps the config off the tiles. The relation is what applies it.
	p.app.OnRecordCreateExecute("edge_configs").BindFunc(func(e *core.RecordEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		if !e.Record.GetBool("default_enabled") || !nativeTrafficKind(e.Record.GetString("kind")) {
			return nil
		}
		return attachEdgeConfigToServices(e.App, e.Record.Id)
	})

	// Runner watches and edge reconciliation have different wake-up conditions. In
	// particular, runner heartbeats must not wake unchanged proxy snapshots.
	createdOrDeleted := func(e *core.RecordEvent) error {
		if edgeRecordAffectsConfig(e.App, e.Record) {
			p.edgeNotifier.notify()
		}
		return e.Next()
	}
	updated := func(e *core.RecordEvent) error {
		if edgeRecordAffectsConfig(e.App, e.Record) && edgeConfigChanged(e.Record) {
			p.edgeNotifier.notify()
		}
		return e.Next()
	}
	collections := []string{"platform_config", "edges", "services", "cells", "namespaces", "domains", "edge_configs", "volumes", "pages", "service_routes", "kproxy_assets", "runtimes", "regions", "runner_pools", "tiers", "tier_groups"}
	p.app.OnRecordAfterCreateSuccess(collections...).BindFunc(createdOrDeleted)
	p.app.OnRecordAfterDeleteSuccess(collections...).BindFunc(createdOrDeleted)
	p.app.OnRecordAfterUpdateSuccess(collections...).BindFunc(updated)
}

func edgeRecordAffectsConfig(app core.App, r *core.Record) bool {
	orig := r.Original()
	switch r.Collection().Name {
	case "platform_config":
		return edgePlatformConfigRecord(r) || edgePlatformConfigRecord(orig)
	case "edges", "namespaces", "domains", "edge_configs", "pages", "service_routes", "regions", "runner_pools", "tiers", "tier_groups":
		return true
	case "kproxy_assets":
		// CertMagic also stores accounts, locks and challenge tokens here. Only the files
		// the edge is sent change its config.
		return kproxyAssetServed(r.GetString("path")) || (orig != nil && kproxyAssetServed(orig.GetString("path")))
	case "services":
		return r.GetString("type") == "web" || (orig != nil && orig.GetString("type") == "web")
	case "volumes":
		return r.GetBool("s3") || (orig != nil && orig.GetBool("s3"))
	case "runtimes":
		// Routes carry their service's runtime's client IP header.
		return r.GetString("client_ip_header") != "" || (orig != nil && orig.GetString("client_ip_header") != "")
	case "cells":
		serviceIDs := []string{r.GetString("service")}
		if orig != nil {
			serviceIDs = append(serviceIDs, orig.GetString("service"))
		}
		for _, id := range serviceIDs {
			svc, err := app.FindRecordById("services", id)
			if err != nil || svc.GetString("type") == "web" {
				return true
			}
		}
	}
	return false
}

// kproxyAssetServed reports whether a stored asset is part of what an edge is sent:
// a certificate or its key, a paired S3 certificate, or an imported platform certificate.
func kproxyAssetServed(path string) bool {
	switch {
	case strings.HasPrefix(path, "certificates/"):
		return strings.HasSuffix(path, ".crt") || strings.HasSuffix(path, ".key")
	case strings.HasPrefix(path, "storage-certificates/"), strings.HasPrefix(path, "imported/"):
		return true
	}
	return false
}

func edgePlatformConfigRecord(r *core.Record) bool {
	return r != nil && r.GetString("scope") == "global" && slices.Contains(edgePlatformConfigKeys, r.GetString("key"))
}

func edgeConfigChanged(r *core.Record) bool {
	if r.Collection().Name == "namespaces" && namespaceOverdrawn(r) != namespaceOverdrawn(r.Original()) {
		return true
	}
	if r.Collection().Name == "platform_config" {
		return fieldsChanged(r, "key", "scope", "value")
	}
	return fieldsChanged(r, edgeConfigFields[r.Collection().Name]...)
}

func fieldsChanged(r *core.Record, fields ...string) bool {
	orig := r.Original()
	if orig == nil {
		return true
	}
	for _, field := range fields {
		if fmt.Sprint(orig.Get(field)) != fmt.Sprint(r.Get(field)) {
			return true
		}
	}
	return false
}

// info gives the console the platform's settings. Each region's domains and whether On-demand
// works there are in /api/platform/regions.
func (p *Platform) info(e *core.RequestEvent) error {
	return e.JSON(200, map[string]any{
		"namespace_creation":    isUser(e.Auth) && userMayCreateNamespaces(e.App, e.Auth),
		"monitoring_url":        configString(e.App, "monitoring.public_url"),
		"file_upload_chunk_mb":  fileUploadChunkMB(e.App),
		"stay_current_required": stayCurrentRequired(e.App),
		// Billionths of a dollar per MB of file data an export archives. 0 is free.
		"export_per_mb": ExportPrice(e.App),
	})
}

func attachDefaultEdgeConfigs(app core.App, rec *core.Record) error {
	if rec.GetString("type") != "web" {
		return nil
	}
	defaults, err := app.FindAllRecords("edge_configs", dbx.HashExp{"default_enabled": true})
	if err != nil {
		return err
	}
	ids := rec.GetStringSlice("edge_configs")
	kinds := map[string]bool{}
	for _, id := range ids {
		if cfg, err := app.FindRecordById("edge_configs", id); err == nil {
			kinds[cfg.GetString("kind")] = true
		}
	}
	for _, cfg := range defaults {
		if kinds[cfg.GetString("kind")] {
			continue
		}
		if !nativeTrafficKind(cfg.GetString("kind")) {
			continue
		}
		available, err := trafficAvailability(app, serviceRegionID(app, rec))
		if err != nil {
			return err
		}
		if !available[cfg.GetString("kind")] {
			return errors.New("A default traffic capability is unavailable on the serving edges.")
		}
		if slices.Contains(ids, cfg.Id) {
			continue
		}
		ids = append(ids, cfg.Id)
	}
	if len(ids) > 0 {
		rec.Set("edge_configs", ids)
	}
	return nil
}

// attachEdgeConfigToServices links a newly created default config onto services that already exist.
func attachEdgeConfigToServices(app core.App, id string) error {
	profile, err := app.FindRecordById("edge_configs", id)
	if err != nil {
		return err
	}
	services, err := app.FindAllRecords("services")
	if err != nil {
		return err
	}
	for _, svc := range services {
		if svc.GetString("type") != "web" {
			continue
		}
		ids := svc.GetStringSlice("edge_configs")
		if slices.Contains(ids, id) {
			continue
		}
		conflict := false
		for _, selected := range ids {
			if cfg, err := app.FindRecordById("edge_configs", selected); err == nil && cfg.GetString("kind") == profile.GetString("kind") {
				conflict = true
				break
			}
		}
		if conflict {
			continue
		}
		svc.Set("edge_configs", append(ids, id))
		if err := app.Save(svc); err != nil {
			return err
		}
	}
	return nil
}

func configString(app core.App, key string) string {
	rec, err := app.FindFirstRecordByFilter("platform_config", "key = {:k} && scope = 'global'", dbx.Params{"k": key})
	if err != nil {
		return ""
	}
	var s string
	_ = json.Unmarshal([]byte(rec.GetString("value")), &s)
	return s
}
