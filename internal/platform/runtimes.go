package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"angelcloud/backend/api"

	"github.com/pocketbase/dbx"
	validation "github.com/pocketbase/ozzo-validation/v4"
	"github.com/pocketbase/pocketbase/core"
)

// The runtime fields that change what ends up in the template.
// envs and smoke_tests don't, so changing them never triggers a new build.
var templateFields = []string{"base_packages", "packages", "files", "setup_commands"}

type runtimeFile = api.RuntimeFile

// RequiredEnv is one variable a service on this runtime must set. Secret means the value
// has to be stored as a secret. Immutable means the value is set when the service is
// created and cannot be changed afterwards. Default is the starting value the console
// fills in when the service is created. The user can change it before the first save.
type RequiredEnv struct {
	Secret      bool   `json:"secret"`
	Immutable   bool   `json:"immutable,omitzero"`
	Description string `json:"description,omitempty"`
	Default     string `json:"default,omitempty"`
}

const (
	requiredEnvDescriptionMax = 200
	// An environment value is at most this long, so a default has to fit in one.
	requiredEnvDefaultMax = 65536
)

func (p *Platform) bindRuntimes() {
	p.app.OnRecordValidate("runtimes").BindFunc(func(e *core.RecordEvent) error {
		if err := validateRuntime(e.Record); err != nil {
			return err
		}
		hash, err := definitionHash(e.Record)
		if err != nil {
			return err
		}
		e.Record.Set("definition_hash", hash)
		return e.Next()
	})

	queue := func(e *core.RecordEvent) error {
		if _, err := queueRuntimeVersions(e.App, e.Record, false); err != nil {
			e.App.Logger().Error("queueing runtime versions", "runtime", e.Record.Id, "error", err)
		}
		return e.Next()
	}
	// Sunday 00:00 UTC. Rebuilds an unchanged definition so runners install current packages.
	p.app.Cron().MustAdd("rebuildRuntimes", "@weekly", func() { rebuildRuntimes(p.app) })
	p.app.OnRecordAfterCreateSuccess("runtimes").BindFunc(queue)
	p.app.OnRecordAfterUpdateSuccess("runtimes").BindFunc(queue)

	// A runner that's gone never reports its retired templates destroyed.
	p.app.OnRecordAfterDeleteSuccess("runners").BindFunc(func(e *core.RecordEvent) error {
		dropOrphanedRuntimeVersions(e.App)
		return e.Next()
	})
	p.app.OnRecordUpdate("runners").BindFunc(func(e *core.RecordEvent) error {
		before := e.Record.Original().GetString("status")
		if err := e.Next(); err != nil {
			return err
		}
		if e.Record.GetString("status") == "dead" && before != "dead" {
			dropOrphanedRuntimeVersions(e.App)
		}
		return nil
	})
}

func validateRuntime(r *core.Record) error {
	var strs []string
	if err := decodeField(r, "base_packages", &strs); err != nil || len(strs) == 0 {
		return validation.Errors{"base_packages": validation.NewError("validation_invalid", "Must be a non-empty list of package names.")}
	}
	for _, f := range []string{"packages", "setup_commands", "smoke_tests"} {
		if err := decodeField(r, f, &strs); err != nil {
			return validation.Errors{f: validation.NewError("validation_invalid", "Must be a list of strings.")}
		}
	}
	var files []runtimeFile
	if err := decodeField(r, "files", &files); err != nil {
		return validation.Errors{"files": validation.NewError("validation_invalid", "Must be a list of {path, contents, mode, owner?}.")}
	}
	for i, file := range files {
		if _, _, err := api.ParseRuntimeOwner(file.Owner); err != nil {
			return validation.Errors{"files": validation.NewError("validation_invalid", fmt.Sprintf("File %d owner: %s", i+1, err))}
		}
	}
	var envs map[string]string
	if err := decodeField(r, "envs", &envs); err != nil {
		return validation.Errors{"envs": validation.NewError("validation_invalid", "Must be an object of string values.")}
	}
	required, err := parseRequiredEnvs(r.GetString("required_envs"))
	if err != nil {
		return validation.Errors{"required_envs": validation.NewError("validation_invalid", "Must be an object of {secret, immutable, description, default}, for example {\"POSTGRES_PASSWORD\": {\"secret\": true, \"immutable\": true}}.")}
	}
	for key, spec := range required {
		if msg := checkEnvKey(key); msg != "" {
			return validation.Errors{"required_envs": validation.NewError("validation_invalid", msg)}
		}
		if _, fixed := envs[key]; fixed {
			return validation.Errors{"required_envs": validation.NewError("validation_fixed", key+" is already set in envs. A required variable is one the user sets.")}
		}
		if utf8.RuneCountInString(spec.Description) > requiredEnvDescriptionMax {
			return validation.Errors{"required_envs": validation.NewError("validation_invalid", key+"'s description is too long.")}
		}
		if spec.Default != "" && strings.TrimSpace(spec.Default) == "" {
			return validation.Errors{"required_envs": validation.NewError("validation_invalid", key+"'s default is empty.")}
		}
		if utf8.RuneCountInString(spec.Default) > requiredEnvDefaultMax {
			return validation.Errors{"required_envs": validation.NewError("validation_invalid", key+"'s default is too long.")}
		}
	}
	if shell := strings.TrimSpace(r.GetString("shell")); shell != "" && !shellPath(shell) {
		return validation.Errors{"shell": validation.NewError("validation_invalid", "Must be an absolute path, for example /bin/sh.")}
	}
	exampleFilename, exampleCode := r.GetString("example_source_filename"), r.GetString("example_source_code")
	if exampleFilename != "" || exampleCode != "" {
		if !validSourceFilename(exampleFilename) {
			return validation.Errors{"example_source_filename": validation.NewError("validation_invalid", "Use a single filename with letters, digits, dots, dashes or underscores.")}
		}
		if exampleCode == "" {
			return validation.Errors{"example_source_code": validation.NewError("validation_required", "Add example code for the editor.")}
		}
	}
	if raw := strings.TrimSpace(r.GetString("required_mount_path")); raw != "" {
		if !r.GetBool("application") {
			return validation.Errors{"required_mount_path": validation.NewError("validation_invalid", "Only an application can require a mount path.")}
		}
		cleaned, msg := cleanMountPath(raw)
		if msg != "" {
			return validation.Errors{"required_mount_path": validation.NewError("validation_invalid", "Must be a path under /srv, for example data.")}
		}
		r.Set("required_mount_path", cleaned)
	}
	return nil
}

// parseRequiredEnvs reads a runtime's required_envs. An empty field means none.
// Unknown keys inside an entry are refused, so a typo isn't silently ignored.
func parseRequiredEnvs(raw string) (map[string]RequiredEnv, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var out map[string]RequiredEnv
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("trailing data")
	}
	return out, nil
}

// decodeField decodes a JSON field into dst; an empty field leaves dst at its zero value.
func decodeField(r *core.Record, field string, dst any) error {
	raw := r.GetString(field)
	if raw == "" || raw == "null" {
		return nil
	}
	return json.Unmarshal([]byte(raw), dst)
}

func definitionHash(r *core.Record) (string, error) {
	def := map[string]any{}
	for _, f := range templateFields {
		var v any
		if err := decodeField(r, f, &v); err != nil {
			return "", err
		}
		def[f] = v
	}
	// encoding/json sorts map keys, so this is canonical.
	b, err := json.Marshal(def)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// queueRuntimeVersions makes sure every pool of an enabled runtime has a version
// matching the current definition, queueing one where it doesn't. rebuild queues a
// new version even when one is already ready, so a weekly run picks up package
// updates; a pool that already has a version queued or building is left alone.
// The count is how many versions were queued.
func queueRuntimeVersions(app core.App, runtime *core.Record, rebuild bool) (int, error) {
	if !runtime.GetBool("enabled") {
		return 0, nil
	}
	hash := runtime.GetString("definition_hash")
	col, err := app.FindCollectionByNameOrId("runtime_versions")
	if err != nil {
		return 0, err
	}
	queued := 0
	err = app.RunInTransaction(func(txApp core.App) error {
		for _, pool := range runtime.GetStringSlice("pools") {
			existing, err := txApp.FindAllRecords("runtime_versions",
				dbx.HashExp{"runtime": runtime.Id, "pool": pool},
			)
			if err != nil {
				return err
			}
			latest := 0
			current := false
			busy := false
			for _, v := range existing {
				latest = max(latest, v.GetInt("version"))
				status := v.GetString("status")
				if status == "queued" || status == "building" {
					busy = true
				}
				if v.GetString("definition_hash") == hash && status != "failed" && status != "retired" {
					current = true
				}
			}
			// A definition change still queues beside an in-progress build of the old
			// one. A weekly rebuild waits, so versions don't pile up.
			if rebuild && busy || !rebuild && current {
				continue
			}
			v := core.NewRecord(col)
			v.Set("runtime", runtime.Id)
			v.Set("pool", pool)
			v.Set("version", latest+1)
			v.Set("definition_hash", hash)
			v.Set("status", "queued")
			v.Set("snapshot", fmt.Sprintf("templates/%s/v%d@ready", runtime.Id, latest+1))
			if err := txApp.Save(v); err != nil {
				return err
			}
			queued++
		}
		return nil
	})
	return queued, err
}

// rebuildRuntimes is the weekly cron: drop templates nothing is using, then queue
// one new build per enabled runtime and pool.
func rebuildRuntimes(app core.App) {
	retired := retireUnusedRuntimeVersions(app)
	runtimes, err := app.FindAllRecords("runtimes", dbx.HashExp{"enabled": true})
	if err != nil {
		app.Logger().Error("weekly runtime rebuild", "error", err)
		return
	}
	queued := 0
	for _, rt := range runtimes {
		n, err := queueRuntimeVersions(app, rt, true)
		if err != nil {
			app.Logger().Error("weekly runtime rebuild", "runtime", rt.GetString("name"), "error", err)
			continue
		}
		queued += n
	}
	app.Logger().Info("weekly runtime rebuild", "runtimes", len(runtimes), "queued", queued, "retired", retired)
}

// retireUnusedRuntimeVersions marks ready or failed versions retired when no template
// is still needed. Kept: the newest ready version of each runtime on each pool (so the
// next deploy has one), the newest finished one when it failed (so its build log stays
// until a newer build of that runtime finishes), anything a service, cell, checkout or
// build is using, and anything queued or building. The runner destroys a retired
// version's dataset and then the record goes away; see dropOrphanedRuntimeVersions for
// a runner that's gone.
func retireUnusedRuntimeVersions(app core.App) int {
	used, err := runtimeVersionsInUse(app)
	if err != nil {
		app.Logger().Error("retiring runtime versions", "error", err)
		return 0
	}
	versions, err := app.FindAllRecords("runtime_versions")
	if err != nil {
		app.Logger().Error("retiring runtime versions", "error", err)
		return 0
	}
	// runtime + pool → highest ready version, and highest finished (ready or failed) one.
	newest, finished := map[string]*core.Record{}, map[string]*core.Record{}
	higher := func(m map[string]*core.Record, k string, v *core.Record) {
		if cur := m[k]; cur == nil || v.GetInt("version") > cur.GetInt("version") {
			m[k] = v
		}
	}
	for _, v := range versions {
		k := v.GetString("runtime") + "/" + v.GetString("pool")
		switch v.GetString("status") {
		case "ready":
			higher(newest, k, v)
			higher(finished, k, v)
		case "failed":
			higher(finished, k, v)
		}
	}
	retired := 0
	for _, v := range versions {
		switch v.GetString("status") {
		case "queued", "building", "retired":
			continue
		}
		if used[v.Id] {
			continue
		}
		k := v.GetString("runtime") + "/" + v.GetString("pool")
		if newest[k] != nil && newest[k].Id == v.Id || finished[k] != nil && finished[k].Id == v.Id {
			continue
		}
		v.Set("status", "retired")
		if err := app.Save(v); err != nil {
			app.Logger().Error("retiring runtime version", "id", v.Id, "error", err)
			continue
		}
		retired++
	}
	dropOrphanedRuntimeVersions(app)
	return retired
}

// dropOrphanedRuntimeVersions removes retired versions no runner will ever report
// destroyed: the runner that built it was deleted (which clears built_by) or is dead.
// Its datasets went with that machine.
func dropOrphanedRuntimeVersions(app core.App) int {
	retired, err := app.FindAllRecords("runtime_versions", dbx.HashExp{"status": "retired"})
	if err != nil {
		app.Logger().Error("dropping orphaned runtime versions", "error", err)
		return 0
	}
	dropped := 0
	for _, v := range retired {
		if id := v.GetString("built_by"); id != "" {
			if r, err := app.FindRecordById("runners", id); err == nil && r.GetString("status") != "dead" {
				continue
			}
		}
		if err := app.Delete(v); err != nil {
			app.Logger().Error("dropping orphaned runtime version", "id", v.Id, "error", err)
			continue
		}
		dropped++
	}
	return dropped
}

// runtimeVersionsInUse is every runtime version whose template a service, a cell,
// or a checkout/build still needs.
func runtimeVersionsInUse(app core.App) (map[string]bool, error) {
	var rows []struct {
		ID string `db:"runtime_version"`
	}
	err := app.DB().NewQuery(`
		SELECT DISTINCT runtime_version AS runtime_version FROM releases
		WHERE runtime_version != ''
		AND (
			id IN (SELECT release FROM services WHERE release != '')
			OR id IN (SELECT release FROM cells WHERE release != '')
			OR status IN ('queued', 'checking_out', 'building')
		)`).All(&rows)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, r := range rows {
		used[r.ID] = true
	}
	return used, nil
}
