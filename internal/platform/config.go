package platform

import (
	"encoding/json"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"

	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func (p *Platform) bindPlatformConfig() {
	// Invalid config never gets saved, so it never gets a revision.
	p.app.OnRecordValidate("platform_config").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("key") == logsVictoriaURLKey {
			if e.Record.GetString("scope") != "global" {
				return validation.Errors{"scope": validation.NewError("validation_global", "Service logging can only be configured globally.")}
			}
			if err := validateVictoriaLogsURL(e.Record.GetString("value")); err != nil {
				return validation.Errors{"value": validation.NewError("validation_url", err.Error())}
			}
		}
		if key := e.Record.GetString("key"); strings.HasPrefix(key, demoKeyPrefix) {
			if err := validateDemoConfig(key, e.Record.GetString("scope"), e.Record.GetString("value")); err != nil {
				return err
			}
		}
		if err := validateAgainstSchema(e.Record.GetString("schema"), e.Record.GetString("value")); err != nil {
			return validation.Errors{"value": validation.NewError("validation_schema", err.Error())}
		}
		// Namespace limits and the namespace switch have a fixed shape.
		switch e.Record.GetString("key") {
		case limitCPUKey, limitMemoryKey, limitStorageKey, limitNetworksKey, limitPagesKey, limitRepoKey, limitBuildSecKey, limitBuildMBKey:
			if err := validateLimitConfig(e.Record.GetString("key"), e.Record.GetString("value")); err != nil {
				return err
			}
		case onDemandIdleTimeoutKey, onDemandWakeTimeoutKey:
			if e.Record.GetString("scope") != "global" {
				return validation.Errors{"scope": validation.NewError("validation_global", "On-demand timeouts are global.")}
			}
			var seconds float64
			if err := json.Unmarshal([]byte(e.Record.GetString("value")), &seconds); err != nil || seconds < 1 || seconds != math.Trunc(seconds) || seconds > math.MaxUint32 {
				return validation.Errors{"value": validation.NewError("validation_seconds", "Enter a whole number from 1 to 4294967295 seconds.")}
			}
			if e.Record.GetString("key") == onDemandWakeTimeoutKey && seconds >= 100 {
				return validation.Errors{"value": validation.NewError("validation_seconds", "Wake timeout must be under 100 seconds.")}
			}
		case monthlyAllowanceKey:
			if e.Record.GetString("scope") != "global" {
				return validation.Errors{"scope": validation.NewError("validation_global", "The monthly allowance is global.")}
			}
			var value *float64
			if err := json.Unmarshal([]byte(e.Record.GetString("value")), &value); err != nil || value == nil || *value < 0 || *value != math.Trunc(*value) {
				return validation.Errors{"value": validation.NewError("validation_credits", "Must be a whole number of billionths of a dollar, 0 or more.")}
			}
		case storageDiskPriceKey, storageS3PriceKey:
			var v float64
			if err := json.Unmarshal([]byte(e.Record.GetString("value")), &v); err != nil || v < 0 {
				return validation.Errors{"value": validation.NewError("validation_credits", "Must be a number of billionths of a dollar per MB-hour, 0 or more.")}
			}
		case storageExportPriceKey:
			var v float64
			if err := json.Unmarshal([]byte(e.Record.GetString("value")), &v); err != nil || v < 0 {
				return validation.Errors{"value": validation.NewError("validation_credits", "Must be a number of billionths of a dollar per MB, 0 or more.")}
			}
		case userNamespacesKey, repoSweepKey:
			var allowed bool
			if err := json.Unmarshal([]byte(e.Record.GetString("value")), &allowed); err != nil {
				return validation.Errors{"value": validation.NewError("validation_bool", "Must be true or false.")}
			}
		case stayCurrentRequiredKey:
			if e.Record.GetString("scope") != "global" {
				return validation.Errors{"scope": validation.NewError("validation_global", "Stay Current enforcement is global.")}
			}
			if value := e.Record.GetString("value"); value != "true" && value != "false" {
				return validation.Errors{"value": validation.NewError("validation_bool", "Must be true or false.")}
			}
		case cloudflareAPITokenKey:
			if e.Record.GetString("scope") != "global" {
				return validation.Errors{"scope": validation.NewError("validation_global", "Cloudflare DNS credentials are global.")}
			}
			var token string
			if json.Unmarshal([]byte(e.Record.GetString("value")), &token) != nil || strings.TrimSpace(token) == "" {
				return validation.Errors{"value": validation.NewError("validation_token", "Provide a non-empty JSON string containing the Cloudflare API token.")}
			}
		case googleBackupConfigKey:
			if e.Record.GetString("scope") != "global" {
				return validation.Errors{"scope": validation.NewError("validation_global", "Backup OAuth settings are global.")}
			}
			if _, err := parseGoogleBackupOAuth(e.Record.GetString("value")); err != nil {
				return validation.Errors{"value": validation.NewError("validation_oauth", "Provide client_id, client_secret, and an HTTPS redirect_url without credentials, query, or fragment.")}
			}
		case githubAppKey:
			if e.Record.GetString("scope") != "global" {
				return validation.Errors{"scope": validation.NewError("validation_global", "GitHub App settings are global.")}
			}
			if _, err := parseGitHubApp(e.Record.GetString("value")); err != nil {
				return validation.Errors{"value": validation.NewError("validation_github_app", err.Error())}
			}
		case turnstileConfigKey:
			if e.Record.GetString("scope") != "global" {
				return validation.Errors{"scope": validation.NewError("validation_global", "Captcha keys are global.")}
			}
			if _, ok := parseTurnstileConfig(e.Record.GetString("value")); !ok {
				return validation.Errors{"value": validation.NewError("validation_turnstile", `Provide {"site_key": "…", "secret_key": "…"} from the Turnstile widget.`)}
			}
		case buildCacheEnvsKey:
			if err := validateBuildCacheEnvs(e.Record.GetString("value")); err != nil {
				return validation.Errors{"value": err}
			}
		}
		return e.Next()
	})
	p.app.OnRecordCreate("platform_config").BindFunc(func(e *core.RecordEvent) error {
		e.Record.Set("version", 1)
		return saveStayCurrentPolicy(e)
	})
	p.app.OnRecordUpdate("platform_config").BindFunc(func(e *core.RecordEvent) error {
		e.Record.Set("version", e.Record.Original().GetInt("version")+1)
		return saveStayCurrentPolicy(e)
	})

}

const onDemandIdleTimeoutKey = "ondemand.idle_timeout_sec"
const onDemandWakeTimeoutKey = "ondemand.wake_timeout_sec"
const logsVictoriaURLKey = "logs.victorialogs_url"
const buildCacheEnvsKey = "runner.build_cache_envs"

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// validateBuildCacheEnvs checks the variables a build may point at the family cache.
// An empty object is allowed. Names are environment variable names and values are strings.
func validateBuildCacheEnvs(raw string) error {
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
		return validation.NewError("validation_object", "Must be a JSON object of environment variable names to strings.")
	}
	for name, value := range obj {
		if !envNameRe.MatchString(name) {
			return validation.NewError("validation_env_name", "Use environment variable names, like npm_config_cache.")
		}
		if _, ok := value.(string); !ok {
			return validation.NewError("validation_env_value", "Each value must be a string.")
		}
	}
	return nil
}

func validateServiceProxy(raw string) error {
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
		return validation.NewError("validation_object", "Must be a JSON object.")
	}
	var reserved []string
	for key, value := range obj {
		if key == "headers" {
			if err := validateProxyHeaders(value); err != nil {
				return err
			}
			continue
		}
		if serviceProxyReserved[key] {
			reserved = append(reserved, key)
		}
	}
	slices.Sort(reserved)
	if len(reserved) > 0 {
		return validation.NewError("validation_reserved", "The backend sets these fields: "+strings.Join(reserved, ", ")+".")
	}
	return nil
}

func validateProxyHeaders(value any) error {
	headers, ok := value.(map[string]any)
	if !ok || headers == nil {
		return validation.NewError("validation_object", "headers must be a JSON object.")
	}
	if _, ok := headers["request"]; ok {
		return validation.NewError("validation_reserved", "The backend sets headers.request.")
	}
	for key := range headers {
		if key != "response" {
			return validation.NewError("validation_object", "headers only accepts response.")
		}
	}
	if _, ok := headers["response"].(map[string]any); !ok || headers["response"] == nil {
		return validation.NewError("validation_object", "headers.response must be a JSON object.")
	}
	return nil
}

func validateVictoriaLogsURL(raw string) error {
	var value string
	if err := json.Unmarshal([]byte(raw), &value); err != nil || value == "" {
		return validation.NewError("validation_url", "Must be a non-empty JSON string containing an HTTP(S) base URL.")
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return validation.NewError("validation_url", "Must be an HTTP(S) base URL without credentials, query, or fragment.")
	}
	return nil
}

// Backend credentials stay out of general runner config.
func runnerConfigKey(key string) bool {
	return key != "" && key != cloudflareAPITokenKey && key != monthlyAllowanceKey && !strings.HasPrefix(key, "ondemand.") && !strings.HasPrefix(key, "monitoring.") && !strings.HasPrefix(key, "storage.export.") && !strings.HasPrefix(key, "auth.") && !strings.HasPrefix(key, "github.") && !strings.HasPrefix(key, demoKeyPrefix)
}

// validateAgainstSchema checks a JSON value against a JSON Schema; an empty schema accepts anything.
func validateAgainstSchema(schema, value string) error {
	if schema == "" || schema == "null" {
		return nil
	}
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(schema))
	if err != nil {
		return err
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("schema.json", doc); err != nil {
		return err
	}
	sch, err := c.Compile("schema.json")
	if err != nil {
		return err
	}
	if value == "" {
		value = "null"
	}
	inst, err := jsonschema.UnmarshalJSON(strings.NewReader(value))
	if err != nil {
		return err
	}
	return sch.Validate(inst)
}
