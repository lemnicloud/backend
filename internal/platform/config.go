package platform

import (
	"encoding/json"
	"strings"

	validation "github.com/pocketbase/ozzo-validation/v4"
	"github.com/pocketbase/pocketbase/core"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func (p *Platform) bindPlatformConfig() {
	// Invalid config never gets saved, so it never gets a revision.
	p.app.OnRecordValidate("platform_config").BindFunc(func(e *core.RecordEvent) error {
		if err := validateAgainstSchema(e.Record.GetString("schema"), e.Record.GetString("value")); err != nil {
			return validation.Errors{"value": validation.NewError("validation_schema", err.Error())}
		}
		// Namespace limits and the namespace switch have a fixed shape.
		switch e.Record.GetString("key") {
		case limitCPUKey, limitMemoryKey, limitStorageKey, limitNetworksKey:
			if err := validateLimitConfig(e.Record.GetString("key"), e.Record.GetString("value")); err != nil {
				return err
			}
		case userNamespacesKey:
			var allowed bool
			if err := json.Unmarshal([]byte(e.Record.GetString("value")), &allowed); err != nil {
				return validation.Errors{"value": validation.NewError("validation_bool", "Must be true or false.")}
			}
		}
		return e.Next()
	})
	p.app.OnRecordCreate("platform_config").BindFunc(func(e *core.RecordEvent) error {
		e.Record.Set("version", 1)
		return e.Next()
	})
	p.app.OnRecordUpdate("platform_config").BindFunc(func(e *core.RecordEvent) error {
		e.Record.Set("version", e.Record.Original().GetInt("version")+1)
		return e.Next()
	})
}

// runnerConfigKey reports whether runners get a platform_config key. monitoring.* keys,
// the Grafana password among them, stay in the backend.
func runnerConfigKey(key string) bool {
	return !strings.HasPrefix(key, "monitoring.")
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
