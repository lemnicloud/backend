package platform

import (
	"crypto/cipher"
	"fmt"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/spf13/cast"

	"angelcloud/backend/internal/platformkey"
)

// Fields stored encrypted with their namespace's key, by collection. Each one is kept in a hidden
// <field>_sealed column. In memory a record carries the plain value under the field's own name,
// which is never saved: code sets it like a normal field, and it's sealed as the record is written.
// A record loaded from the database doesn't have it, so read it with sealedValue.
var sealedFields = map[string][]string{
	"backup_connections": {"token"},
	"github_connections": {"access_token", "refresh_token"},
	"services":           {"repo_url", "source_code"},
	"releases":           {"source_code"},
	"secrets":            {"password", "private_key", "passphrase", "secret"},
	"webhooks":           {"secret"},
}

func sealedColumn(field string) string { return field + "_sealed" }

// sealedValue returns a field's plain value: the one set in memory, or else the stored one.
func sealedValue(app core.App, r *core.Record, field string) (string, error) {
	if v := r.GetRaw(field); v != nil {
		return cast.ToString(v), nil
	}
	return openSealed(app, r, field)
}

func openSealed(app core.App, r *core.Record, field string) (string, error) {
	sealed := r.GetString(sealedColumn(field))
	if sealed == "" {
		return "", nil
	}
	aead, err := dataCipher(app, r.GetString("namespace"))
	if err != nil {
		return "", err
	}
	value, err := platformkey.OpenField(aead, r.GetString("namespace"), r.Collection().Name, r.Id, field, sealed)
	if err != nil {
		return "", fmt.Errorf("decrypting %s of %s %s: %w", field, r.Collection().Name, r.Id, err)
	}
	return value, nil
}

func dataCipher(app core.App, namespaceID string) (cipher.AEAD, error) {
	ns, err := app.FindRecordById("namespaces", namespaceID)
	if err != nil {
		return nil, err
	}
	return platformkey.DataCipher(app.DataDir(), ns.Id, ns.GetString("encryption_key"))
}

// loadSealedFields puts a loaded record's plain values in memory, for validation.
func loadSealedFields(app core.App, r *core.Record) error {
	for _, field := range sealedFields[r.Collection().Name] {
		if r.GetRaw(field) != nil {
			continue
		}
		value, err := openSealed(app, r, field)
		if err != nil {
			return err
		}
		r.SetRaw(field, value)
	}
	return nil
}

// sealFields encrypts the values set in memory. An unchanged value keeps its ciphertext, so
// saving a record for another reason doesn't rewrite it.
func sealFields(app core.App, r *core.Record) error {
	if r.Id == "" {
		r.Set("id", core.GenerateDefaultRandomId())
	}
	for _, field := range sealedFields[r.Collection().Name] {
		v := r.GetRaw(field)
		if v == nil {
			continue
		}
		value := cast.ToString(v)
		current, err := openSealed(app, r, field)
		if err != nil {
			return err
		}
		if value == current {
			continue
		}
		sealed := ""
		if value != "" {
			aead, err := dataCipher(app, r.GetString("namespace"))
			if err != nil {
				return err
			}
			sealed, err = platformkey.SealField(aead, r.GetString("namespace"), r.Collection().Name, r.Id, field, value)
			if err != nil {
				return err
			}
		}
		r.Set(sealedColumn(field), sealed)
	}
	return nil
}

// bindSealedFields must bind before anything that compares a record's columns as it's written,
// such as the revision hook, so those see the new ciphertext.
func (p *Platform) bindSealedFields() {
	seal := func(e *core.RecordEvent) error {
		if err := sealFields(e.App, e.Record); err != nil {
			return err
		}
		return e.Next()
	}
	for collection := range sealedFields {
		p.app.OnRecordCreateExecute(collection).BindFunc(seal)
		p.app.OnRecordUpdateExecute(collection).BindFunc(seal)
	}

	// The records API still takes and returns a service's repository URL and source code, so
	// the console doesn't change. PocketBase only loads known fields from a request's body.
	fromBody := func(e *core.RecordRequestEvent) error {
		info, err := e.RequestInfo()
		if err != nil {
			return err
		}
		for _, field := range sealedFields["services"] {
			if v, ok := info.Body[field]; ok {
				e.Record.SetRaw(field, cast.ToString(v))
			}
		}
		return e.Next()
	}
	p.app.OnRecordCreateRequest("services").BindFunc(fromBody)
	p.app.OnRecordUpdateRequest("services").BindFunc(fromBody)
	p.app.OnRecordEnrich("services").BindFunc(func(e *core.RecordEnrichEvent) error {
		e.Record.WithCustomData(true)
		for _, field := range sealedFields["services"] {
			if !sealedFieldRequested(e, field) {
				continue
			}
			value, err := sealedValue(e.App, e.Record, field)
			if err != nil {
				return err
			}
			e.Record.SetRaw(field, value)
		}
		return e.Next()
	})
}

// sealedFieldRequested reports whether a realtime subscription asked for a sealed field. A
// minimal fields list skips the decrypt work; the realtime payload picker would remove the
// field anyway. Full-record subscriptions and normal API requests still decrypt.
func sealedFieldRequested(e *core.RecordEnrichEvent, field string) bool {
	if e.RequestInfo == nil || e.RequestInfo.Context != core.RequestInfoContextRealtime {
		return true
	}
	fields := e.RequestInfo.Query["fields"]
	if fields == "" {
		return true
	}
	for _, name := range strings.Split(fields, ",") {
		name = strings.TrimSpace(name)
		if name == "*" || name == field {
			return true
		}
	}
	return false
}
