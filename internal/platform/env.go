package platform

import (
	"crypto/cipher"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/api"
	"angelcloud/backend/internal/migrations"
	"angelcloud/backend/internal/platformkey"
)

// Variables the platform sets on every service; users can't override them.
const platformEnvPrefix = "ANGEL_"

var reservedEnvKeys = []string{"ADDITIONAL_PORT_1", "ADDITIONAL_PORT_2", "ADDITIONAL_PORT_3", "ADDITIONAL_PORT_4", "ADDITIONAL_PORT_5", "ADDITIONAL_PORT_6", "ADDITIONAL_PORT_7", "ADDITIONAL_PORT_8", "ADDITIONAL_PORT_9", "PORT", "HOME", "USER", "LOGNAME", "SHELL", "PATH"}

// A service's environment goes to its runner once per cell, in a snapshot shared with every
// other tenant on that machine, so its size is limited: per service, and per namespace
// counting each cell. The snapshot's own limit is much higher (see snapshotPartMax).
const (
	maxServiceEnvVars   = 200
	maxEnvValueBytes    = 64 << 10
	maxServiceEnvBytes  = 256 << 10
	maxNamespaceEnvLoad = 4 << 20
)

// A variable's stage says when it's used. A run variable reaches the service and its builds,
// as config vars do on other platforms. A build variable reaches builds only, so a token that
// only a build needs never reaches the running service.
const (
	envStageRun   = "run"
	envStageBuild = "build"
)

type envVarInput struct {
	Key    string  `json:"key"`
	Value  *string `json:"value"` // nil keeps an existing variable's value
	Secret bool    `json:"secret"`
	Stage  string  `json:"stage"` // empty keeps an existing variable's stage, or is run for a new one
}

func recordEnvStage(r *core.Record) string {
	if r.GetString("stage") == envStageBuild {
		return envStageBuild
	}
	return envStageRun
}

// inputEnvStage is the stage a variable about to be saved will have.
func inputEnvStage(v envVarInput, existing *core.Record) string {
	if v.Stage != "" {
		return v.Stage
	}
	if existing != nil {
		return recordEnvStage(existing)
	}
	return envStageRun
}

type putEnvRequest struct {
	Vars []envVarInput `json:"vars"`
}

type envVarOutput struct {
	Key       string `json:"key"`
	Value     string `json:"value"` // always empty for a secret
	Secret    bool   `json:"secret"`
	Immutable bool   `json:"immutable"`
	Stage     string `json:"stage"`
}

// getEnv lists a service's variables for its namespace's readers. Values are encrypted at
// rest, so this is the only way to read them. A secret's value is never returned.
func (p *Platform) getEnv(e *core.RequestEvent) error {
	svc, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return e.NotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "readers") {
		return e.NotFoundError("Service not found.", nil)
	}
	rows, values, err := envValues(e.App, svc)
	if err != nil {
		e.App.Logger().Error("reading environment variables", "service", svc.Id, "error", err)
		return e.InternalServerError("The variables couldn't be read.", nil)
	}
	vars := make([]envVarOutput, 0, len(rows))
	for _, r := range rows {
		v := envVarOutput{Key: r.GetString("key"), Secret: r.GetBool("secret"), Immutable: r.GetBool("immutable"), Stage: recordEnvStage(r)}
		if !v.Secret {
			v.Value = values[v.Key]
		}
		vars = append(vars, v)
	}
	slices.SortFunc(vars, func(a, b envVarOutput) int { return strings.Compare(a.Key, b.Key) })
	return e.JSON(200, map[string]any{"vars": vars})
}

// putEnv replaces a service's whole set of environment variables at once. Like a config
// change on Heroku, it makes a new release of the running code and rolls the service's cells.
func (p *Platform) putEnv(e *core.RequestEvent) error {
	svc, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return e.NotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "writers") {
		return e.NotFoundError("Service not found.", nil)
	}
	var req putEnvRequest
	if err := e.BindBody(&req); err != nil {
		return e.BadRequestError("Invalid body.", err)
	}
	return p.saveEnv(e, svc, req.Vars)
}

type patchEnvRequest struct {
	Set []struct {
		Key    string  `json:"key"`
		Value  *string `json:"value"`
		Secret *bool   `json:"secret"`
		Stage  string  `json:"stage"`
	} `json:"set"`
	Unset []string `json:"unset"`
}

// patchEnv sets and removes only the variables it names and keeps the rest, like Heroku's
// config:set and config:unset. It saves the merged list as putEnv does, in one release.
func (p *Platform) patchEnv(e *core.RequestEvent) error {
	svc, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return e.NotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "writers") {
		return e.NotFoundError("Service not found.", nil)
	}
	var req patchEnvRequest
	if err := e.BindBody(&req); err != nil {
		return e.BadRequestError("Invalid body.", err)
	}
	if len(req.Set) == 0 && len(req.Unset) == 0 {
		return e.BadRequestError("Name at least one variable to set or unset.", nil)
	}
	existing, err := e.App.FindAllRecords("env_vars", dbx.HashExp{"service": svc.Id})
	if err != nil {
		return err
	}
	current := map[string]*core.Record{}
	for _, r := range existing {
		current[r.GetString("key")] = r
	}
	touched := map[string]bool{}
	for _, key := range req.Unset {
		if current[key] == nil {
			return e.BadRequestError(key+" isn't set.", nil)
		}
		if touched[key] {
			return e.BadRequestError(key+" is named twice.", nil)
		}
		touched[key] = true
	}
	var vars []envVarInput
	for _, s := range req.Set {
		if touched[s.Key] {
			return e.BadRequestError(s.Key+" is named twice.", nil)
		}
		touched[s.Key] = true
		v := envVarInput{Key: s.Key, Value: s.Value, Stage: s.Stage}
		if s.Secret != nil {
			v.Secret = *s.Secret
		} else if r := current[s.Key]; r != nil {
			v.Secret = r.GetBool("secret")
		}
		vars = append(vars, v)
	}
	for _, r := range existing {
		if !touched[r.GetString("key")] {
			vars = append(vars, envVarInput{Key: r.GetString("key"), Secret: r.GetBool("secret")})
		}
	}
	return p.saveEnv(e, svc, vars)
}

// saveEnv makes vars the service's whole set of variables, then releases them.
func (p *Platform) saveEnv(e *core.RequestEvent, svc *core.Record, vars []envVarInput) error {
	req := putEnvRequest{Vars: vars}
	var err error
	seen := map[string]bool{}
	for _, v := range req.Vars {
		if msg := checkEnvKey(v.Key); msg != "" {
			return e.BadRequestError(msg, nil)
		}
		if seen[v.Key] {
			return e.BadRequestError(v.Key+" is set twice.", nil)
		}
		seen[v.Key] = true
		if v.Stage != "" && v.Stage != envStageRun && v.Stage != envStageBuild {
			return e.BadRequestError(v.Key+" must be used at run or at build.", nil)
		}
		if v.Value != nil && len(*v.Value) > maxEnvValueBytes {
			return e.BadRequestError(fmt.Sprintf("%s can be up to %d KB.", v.Key, maxEnvValueBytes>>10), nil)
		}
	}
	if msg := unmetRequiredInputs(e.App, svc, req.Vars); msg != "" {
		return e.BadRequestError(msg, nil)
	}
	required, msg := serviceRequiredEnvs(e.App, svc)
	if msg != "" {
		return e.BadRequestError(msg, nil)
	}

	if msg := envSizeProblem(e.App, svc, req.Vars); msg != "" {
		return e.BadRequestError(msg, nil)
	}

	var changed []string
	// Only a change to what the service runs with rolls its cells. A build variable waits
	// for the next deploy.
	rolls := false
	err = e.App.RunInTransaction(func(tx core.App) error {
		existing, stored, err := envValues(tx, svc)
		if err != nil {
			return err
		}
		aead, err := envCipher(tx, svc.GetString("namespace"))
		if err != nil {
			return err
		}
		byKey := map[string]*core.Record{}
		for _, r := range existing {
			byKey[r.GetString("key")] = r
		}
		for _, r := range existing {
			if !seen[r.GetString("key")] {
				// An immutable variable can be removed. It cannot be edited, and the
				// flag is never cleared. A required one is already refused above.
				if err := tx.Delete(r); err != nil {
					return err
				}
				changed = append(changed, "removed "+r.GetString("key"))
				rolls = rolls || recordEnvStage(r) == envStageRun
			}
		}
		col, err := tx.FindCollectionByNameOrId("env_vars")
		if err != nil {
			return err
		}
		for _, v := range req.Vars {
			r := byKey[v.Key]
			if r != nil && envImmutable(r, required) {
				value := stored[v.Key]
				if v.Value != nil {
					value = *v.Value
				}
				if value != stored[v.Key] || v.Secret != r.GetBool("secret") || inputEnvStage(v, r) != recordEnvStage(r) {
					return e.BadRequestError(v.Key+" can't be changed after the service is created.", nil)
				}
				// The runtime's flag sticks on the row, without rolling the cells.
				if !r.GetBool("immutable") {
					r.Set("immutable", true)
					if err := tx.Save(r); err != nil {
						return err
					}
				}
				continue
			}
			if r == nil {
				if v.Value == nil {
					return e.BadRequestError(v.Key+" needs a value.", nil)
				}
				r = core.NewRecord(col)
				r.Set("service", svc.Id)
				r.Set("namespace", svc.GetString("namespace"))
				r.Set("key", v.Key)
				if required[v.Key].Immutable {
					r.Set("immutable", true)
				}
			}
			value := stored[v.Key]
			if v.Value != nil {
				value = *v.Value
			}
			stage := inputEnvStage(v, byKey[v.Key])
			before := envStageRun
			if !r.IsNew() {
				before = recordEnvStage(r)
			}
			if r.IsNew() || value != stored[v.Key] || v.Secret != r.GetBool("secret") || stage != before {
				rolls = rolls || stage == envStageRun || before == envStageRun && !r.IsNew()
				sealed, err := platformkey.SealEnv(aead, svc.GetString("namespace"), svc.Id, v.Key, value)
				if err != nil {
					return err
				}
				r.Set("ciphertext", sealed)
				r.Set("secret", v.Secret)
				r.Set("stage", stage)
				changed = append(changed, "set "+v.Key)
				if err := tx.Save(r); err != nil {
					return err
				}
			}
		}
		if !rolls {
			return nil
		}
		svc.Set("env_version", svc.GetInt("env_version")+1)
		return tx.Save(svc)
	})
	if err != nil {
		return err
	}
	e.Set("activity_environment_keys", changed)
	e.Set("activity_async", rolls)
	if len(changed) == 0 {
		return e.JSON(200, map[string]any{"changed": false})
	}
	if !rolls {
		return e.JSON(200, map[string]any{"changed": true})
	}

	dep, err := envRelease(e.App, svc.Id, principalUserID(e.Auth), changed)
	if err != nil {
		return err
	}
	if err := pruneReleases(e.App, svc.Id); err != nil {
		e.App.Logger().Error("pruning releases", "service", svc.Id, "error", err)
	}
	return e.JSON(200, map[string]any{"changed": true, "deployment": dep})
}

// envRelease makes a new release of a service's running code with its current variables,
// so its cells roll onto them. A service that was never deployed just keeps them for later.
//
// It needs no Git credentials, so a GitHub service's change never waits on GitHub: the
// release is ready, reuses the current checkout (dataset none) and is never sent to a runner
// as a checkout, which is the only snapshot that carries a clone token.
func envRelease(app core.App, serviceID, userID string, changed []string) (*core.Record, error) {
	var dep *core.Record
	err := app.RunInTransaction(func(tx core.App) error {
		svc, err := tx.FindRecordById("services", serviceID)
		if err != nil {
			return err
		}
		current, err := tx.FindRecordById("releases", svc.GetString("release"))
		if err != nil {
			return nil
		}
		releases, err := tx.FindAllRecords("releases", dbx.HashExp{"service": svc.Id})
		if err != nil {
			return err
		}
		version := 0
		for _, r := range releases {
			version = max(version, r.GetInt("version"))
		}
		tree := current.GetString("tree")
		if tree == "" && current.GetString("dataset") != "none" {
			tree = current.Id
		}
		rel, err := newRecord(tx, "releases", map[string]any{
			"service":                svc.Id,
			"namespace":              svc.GetString("namespace"),
			"version":                version + 1,
			"ref":                    current.GetString("ref"),
			"commit_sha":             current.GetString("commit_sha"),
			"pinned":                 current.GetBool("pinned"),
			"source_filename":        current.GetString("source_filename"),
			"runtime_version":        current.GetString("runtime_version"),
			"runtime":                current.GetString("runtime"),
			"pool":                   current.GetString("pool"),
			"runtime_version_number": current.GetInt("runtime_version_number"),
			"runtime_version_string": current.GetString("runtime_version_string"),
			"entrypoint":             releaseEntrypoint(tx, svc, current.GetString("entrypoint")),
			"build_script":           current.GetString("build_script"), // same commit, same build: nothing to rebuild
			"compiled":               current.GetBool("compiled"),
			"target_binary":          current.GetString("target_binary"),
			"root_dir":               current.GetString("root_dir"),
			"port":                   current.GetInt("port"),
			"additional_ports":       additionalPorts(current),
			"status":                 "ready",
			"runner":                 current.GetString("runner"),
			"env_version":            svc.GetInt("env_version"),
			"reason":                 "env",
			"tree":                   tree,
			"dataset":                "none", // same checkout as the release it was copied from
			"checked_out_at":         types.NowDateTime(),
		})
		if err != nil {
			return err
		}
		sort.Strings(changed)
		dep, err = newRecord(tx, "deployments", map[string]any{
			"service":      svc.Id,
			"namespace":    svc.GetString("namespace"),
			"release":      rel.Id,
			"from_release": current.Id,
			"kind":         "env_change",
			"status":       "rolling_out",
			"events":       []deployEvent{{At: types.NowDateTime().String(), Message: "Environment changed (" + strings.Join(changed, ", ") + "); rolling the cells"}},
			"created_by":   userID,
		})
		if err != nil {
			return err
		}
		return setRelease(tx, svc.Id, rel)
	})
	return dep, err
}

// unmetRequiredEnv reports a variable the service's runtime requires and the service
// doesn't have. A required secret stored as a plain variable counts as missing too.
func unmetRequiredEnv(app core.App, svc *core.Record) string {
	required, msg := serviceRequiredEnvs(app, svc)
	if msg != "" || len(required) == 0 {
		return msg
	}
	vars, values, err := envValues(app, svc)
	if err != nil {
		return "The runtime's required variables couldn't be checked."
	}
	have := map[string]*core.Record{}
	for _, v := range vars {
		have[v.GetString("key")] = v
	}
	return unmetRequiredForService(app, svc, required, func(key string) (string, bool, bool) {
		v := have[key]
		// A runtime needs its variables to run, so a build variable doesn't count.
		if v == nil || recordEnvStage(v) != envStageRun {
			return "", false, false
		}
		return values[key], v.GetBool("secret"), true
	})
}

// unmetRequiredInputs is unmetRequiredEnv for a set of variables about to be saved.
// A nil value keeps an existing secret's value.
func unmetRequiredInputs(app core.App, svc *core.Record, vars []envVarInput) string {
	required, msg := serviceRequiredEnvs(app, svc)
	if msg != "" || len(required) == 0 {
		return msg
	}
	rows, stored, err := envValues(app, svc)
	if err != nil {
		return "The runtime's required variables couldn't be checked."
	}
	byKey := map[string]*core.Record{}
	for _, r := range rows {
		byKey[r.GetString("key")] = r
	}
	incoming := map[string]envVarInput{}
	for _, v := range vars {
		incoming[v.Key] = v
	}
	return unmetRequiredForService(app, svc, required, func(key string) (string, bool, bool) {
		v, ok := incoming[key]
		if !ok || inputEnvStage(v, byKey[key]) != envStageRun {
			return "", false, false
		}
		if v.Value == nil {
			if value, ok := stored[key]; ok {
				return value, v.Secret, true
			}
			return "", false, false
		}
		return *v.Value, v.Secret, true
	})
}

// serviceRequiredEnvs reads the runtime's required variables. The string is set when
// the field can't be read; an empty map means the runtime requires nothing.
func serviceRequiredEnvs(app core.App, svc *core.Record) (map[string]RequiredEnv, string) {
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		return nil, ""
	}
	required, err := parseRequiredEnvs(rt.GetString("required_envs"))
	if err != nil {
		return nil, "This runtime's required variables are invalid."
	}
	return required, ""
}

func unmetRequired(required map[string]RequiredEnv, have func(key string) (value string, secret, ok bool)) string {
	var missing, plain []string
	for key, spec := range required {
		value, secret, ok := have(key)
		if !ok || strings.TrimSpace(value) == "" {
			missing = append(missing, key)
			continue
		}
		if spec.Secret && !secret {
			plain = append(plain, key)
		}
	}
	sort.Strings(missing)
	sort.Strings(plain)
	if len(missing) > 0 {
		return "This runtime requires " + joinAnd(missing) + "."
	}
	if len(plain) > 0 {
		return joinAnd(plain) + " must be stored as a secret."
	}
	return ""
}

func joinAnd(keys []string) string {
	switch len(keys) {
	case 0:
		return ""
	case 1:
		return keys[0]
	default:
		return strings.Join(keys[:len(keys)-1], ", ") + " and " + keys[len(keys)-1]
	}
}

func checkEnvKey(key string) string {
	if !migrations.EnvKeyRe.MatchString(key) {
		return fmt.Sprintf("%q isn't a valid variable name.", key)
	}
	if slices.Contains(reservedEnvKeys, key) || strings.HasPrefix(key, platformEnvPrefix) {
		return key + " is set by the platform."
	}
	if strings.HasPrefix(key, "LD_") {
		return "Variables starting with LD_ aren't allowed."
	}
	return ""
}

// envSizeProblem says why a set of variables about to be saved is too large, or "".
func envSizeProblem(app core.App, svc *core.Record, vars []envVarInput) string {
	if len(vars) > maxServiceEnvVars {
		return fmt.Sprintf("A service can have up to %d variables.", maxServiceEnvVars)
	}
	_, stored, err := envValues(app, svc)
	if err != nil {
		return "The variables' size couldn't be checked."
	}
	size := 0
	for _, v := range vars {
		size += len(v.Key)
		if v.Value != nil {
			size += len(*v.Value)
		} else {
			size += len(stored[v.Key])
		}
	}
	if size > maxServiceEnvBytes {
		return fmt.Sprintf("A service's variables can take up to %d KB in all.", maxServiceEnvBytes>>10)
	}
	if msg := envLoadProblem(app, svc, size, svc.GetInt("cell_count")); msg != "" {
		return msg
	}
	return ""
}

// envLoadProblem says why a service with this much environment on this many cells would put
// too much in its namespace's snapshots, or "".
func envLoadProblem(app core.App, svc *core.Record, size, cells int) string {
	var others struct {
		Load int64 `db:"load"`
	}
	// Other services' sizes come from their ciphertext, with no need to decrypt: v1:, then
	// base64 of a 12-byte nonce, the value and a 16-byte tag.
	err := app.DB().NewQuery(`
		SELECT COALESCE(SUM((LENGTH(e.key) + MAX((LENGTH(e.ciphertext) - 3) * 3 / 4 - 28, 0)) * MAX(s.cell_count, 1)), 0) AS load
		FROM env_vars e JOIN services s ON s.id = e.service
		WHERE s.namespace = {:ns} AND s.id != {:svc}`).
		Bind(dbx.Params{"ns": svc.GetString("namespace"), "svc": svc.Id}).One(&others)
	if err != nil {
		return "The variables' size couldn't be checked."
	}
	if others.Load+int64(size)*int64(max(cells, 1)) > maxNamespaceEnvLoad {
		return "This namespace's variables, counted once per cell, would be too large. Remove some variables or run fewer cells."
	}
	return ""
}

// serviceEnvSize is the bytes of a service's stored variables.
func serviceEnvSize(app core.App, serviceID string) (int, error) {
	svc, err := app.FindRecordById("services", serviceID)
	if err != nil {
		return 0, err
	}
	_, values, err := envValues(app, svc)
	if err != nil {
		return 0, err
	}
	size := 0
	for key, value := range values {
		size += len(key) + len(value)
	}
	return size, nil
}

// envImmutable is true when the stored variable is locked, or the runtime now says
// this required variable is set once and then left alone. The flag is only ever
// set. Removing the variable is the way to drop it, and only when it is not required.
func envImmutable(r *core.Record, required map[string]RequiredEnv) bool {
	if r.GetBool("immutable") {
		return true
	}
	return required[r.GetString("key")].Immutable
}

// envCipher returns the key that encrypts the variables of a namespace's services.
func envCipher(app core.App, namespaceID string) (cipher.AEAD, error) {
	ns, err := app.FindRecordById("namespaces", namespaceID)
	if err != nil {
		return nil, err
	}
	return platformkey.EnvCipher(app.DataDir(), ns.Id, ns.GetString("encryption_key"))
}

// envValues reads a service's variables and decrypts them, by key.
func envValues(app core.App, svc *core.Record) ([]*core.Record, map[string]string, error) {
	rows, err := app.FindAllRecords("env_vars", dbx.HashExp{"service": svc.Id})
	if err != nil {
		return nil, nil, err
	}
	values := make(map[string]string, len(rows))
	if len(rows) == 0 {
		return rows, values, nil
	}
	namespace := svc.GetString("namespace")
	aead, err := envCipher(app, namespace)
	if err != nil {
		return nil, nil, err
	}
	for _, r := range rows {
		key := r.GetString("key")
		values[key], err = platformkey.OpenEnv(aead, namespace, svc.Id, key, r.GetString("ciphertext"))
		if err != nil {
			return nil, nil, fmt.Errorf("decrypting %s of service %s: %w", key, svc.Id, err)
		}
	}
	return rows, values, nil
}

// fillNamespaceKeys adds the ZFS keys for namespaces with data on this runner. Dropping a
// dataset needs no key, so drops and deleted volumes don't count. Only the derived ZFS key
// leaves the backend: the namespace key and its environment key never do.
func fillNamespaceKeys(tx core.App, s *api.WatchResponse) error {
	ids := map[string]bool{}
	for _, c := range s.Cells {
		ids[c.NamespaceID] = true
	}
	for _, r := range s.Releases {
		ids[r.NamespaceID] = true
	}
	for _, v := range s.Volumes {
		if v.DesiredState != "deleted" {
			ids[v.NamespaceID] = true
		}
	}
	for _, q := range s.Quotas {
		ids[q.NamespaceID] = true
	}
	for _, r := range s.Repos {
		ids[r.NamespaceID] = true
	}
	delete(ids, "")
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		ns, err := tx.FindRecordById("namespaces", id)
		if err != nil {
			continue
		}
		key, err := platformkey.ZFSKey(tx.DataDir(), ns.Id, ns.GetString("encryption_key"))
		if err != nil {
			return fmt.Errorf("namespace %s: %w", ns.Id, err)
		}
		s.NamespaceKeys = append(s.NamespaceKeys, api.NamespaceKey{NamespaceID: ns.Id, ZFSKey: key})
	}
	return nil
}

// NamespaceZFSKey returns a namespace's raw ZFS key, for an operator moving existing
// datasets under its encryption roots.
func NamespaceZFSKey(app core.App, namespaceID string) ([]byte, error) {
	ns, err := app.FindRecordById("namespaces", namespaceID)
	if err != nil {
		return nil, err
	}
	return platformkey.ZFSKey(app.DataDir(), ns.Id, ns.GetString("encryption_key"))
}

// tierRuntimeEnvs is one runtime's variables from a tier field (envs or build_envs).
// Other runtimes' entries are left out, so a go block is not given to bun.
func tierRuntimeEnvs(tier *core.Record, field, runtimeName string) map[string]string {
	if tier == nil || runtimeName == "" {
		return nil
	}
	var all map[string]map[string]string
	if err := decodeField(tier, field, &all); err != nil {
		return nil
	}
	return all[runtimeName]
}

// serviceEnv is the complete environment of a service's process: the runtime's variables,
// then the tier's variables for this runtime, then the user's, then the platform's, which
// always win. A build also gets build variables. tierEnvs is already the one runtime's map.
func serviceEnv(app core.App, svc, rel *core.Record, runtimeEnvs, tierEnvs map[string]string, forBuild bool) (map[string]string, error) {
	env := map[string]string{}
	for k, v := range runtimeEnvs {
		env[k] = v
	}
	for k, v := range tierEnvs {
		env[k] = v
	}
	rows, values, err := envValues(app, svc)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if forBuild || recordEnvStage(r) == envStageRun {
			env[r.GetString("key")] = values[r.GetString("key")]
		}
	}
	delete(env, "PORT")
	if port := rel.GetInt("port"); port > 0 {
		env["PORT"] = strconv.Itoa(port)
	}
	for _, key := range reservedEnvKeys {
		if strings.HasPrefix(key, "ADDITIONAL_PORT_") {
			delete(env, key)
		}
	}
	for _, p := range additionalPorts(rel) {
		env[fmt.Sprintf("ADDITIONAL_PORT_%d", p.Slot)] = strconv.Itoa(p.Port)
	}
	env["ANGEL_SERVICE_ID"] = svc.Id
	env["ANGEL_SERVICE_NAME"] = svc.GetString("name")
	env["ANGEL_RELEASE_VERSION"] = strconv.Itoa(rel.GetInt("version"))
	env["ANGEL_GIT_COMMIT"] = rel.GetString("commit_sha")
	return env, nil
}
