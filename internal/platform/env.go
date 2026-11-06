package platform

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/internal/migrations"
)

// Variables the platform sets on every service; users can't override them.
const platformEnvPrefix = "ANGEL_"

var reservedEnvKeys = []string{"PORT", "HOME", "USER", "LOGNAME", "SHELL", "PATH"}

// A service's environment goes to its runner once per cell, in a snapshot shared with every
// other tenant on that machine, so its size is limited: per service, and per namespace
// counting each cell. The snapshot's own limit is much higher (see snapshotPartMax).
const (
	maxServiceEnvVars   = 200
	maxServiceEnvBytes  = 256 << 10
	maxNamespaceEnvLoad = 4 << 20
)

type envVarInput struct {
	Key    string  `json:"key"`
	Value  *string `json:"value"` // nil keeps an existing secret's value
	Secret bool    `json:"secret"`
}

type putEnvRequest struct {
	Vars []envVarInput `json:"vars"`
}

// putEnv replaces a service's whole set of environment variables at once. Like a config
// change on Heroku, it makes a new release of the running code and rolls the service's cells.
func (p *Platform) putEnv(e *core.RequestEvent) error {
	svc, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return e.NotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || !slices.Contains(ns.GetStringSlice("writers"), e.Auth.Id) {
		return e.NotFoundError("Service not found.", nil)
	}
	var req putEnvRequest
	if err := e.BindBody(&req); err != nil {
		return e.BadRequestError("Invalid body.", err)
	}
	seen := map[string]bool{}
	for _, v := range req.Vars {
		if msg := checkEnvKey(v.Key); msg != "" {
			return e.BadRequestError(msg, nil)
		}
		if seen[v.Key] {
			return e.BadRequestError(v.Key+" is set twice.", nil)
		}
		seen[v.Key] = true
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
	err = e.App.RunInTransaction(func(tx core.App) error {
		existing, err := tx.FindAllRecords("env_vars", dbx.HashExp{"service": svc.Id})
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
			}
		}
		col, err := tx.FindCollectionByNameOrId("env_vars")
		if err != nil {
			return err
		}
		for _, v := range req.Vars {
			r := byKey[v.Key]
			if r != nil && envImmutable(r, required) {
				value := envValue(r)
				if v.Value != nil {
					value = *v.Value
				}
				if value != envValue(r) || v.Secret != r.GetBool("secret") {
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
			before := envValue(r) + strconv.FormatBool(r.GetBool("secret"))
			value := envValue(r)
			if v.Value != nil {
				value = *v.Value
			}
			// A secret's value moves to the hidden field; the visible one stays empty.
			r.Set("secret", v.Secret)
			if v.Secret {
				r.Set("value", "")
				r.Set("secret_value", value)
			} else {
				r.Set("value", value)
				r.Set("secret_value", "")
			}
			if r.IsNew() || before != value+strconv.FormatBool(v.Secret) {
				changed = append(changed, "set "+v.Key)
				if err := tx.Save(r); err != nil {
					return err
				}
			}
		}
		if len(changed) == 0 {
			return nil
		}
		svc.Set("env_version", svc.GetInt("env_version")+1)
		return tx.Save(svc)
	})
	if err != nil {
		return err
	}
	if len(changed) == 0 {
		return e.JSON(200, map[string]any{"changed": false})
	}

	dep, err := envRelease(e.App, svc.Id, e.Auth.Id, changed)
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
			"service":         svc.Id,
			"namespace":       svc.GetString("namespace"),
			"version":         version + 1,
			"ref":             current.GetString("ref"),
			"commit_sha":      current.GetString("commit_sha"),
			"source_filename": current.GetString("source_filename"),
			"runtime_version": current.GetString("runtime_version"),
			"entrypoint":      current.GetString("entrypoint"),
			"build_script":    current.GetString("build_script"), // same commit, same build: nothing to rebuild
			"port":            current.GetInt("port"),
			"status":          "ready",
			"runner":          current.GetString("runner"),
			"env_version":     svc.GetInt("env_version"),
			"reason":          "env",
			"tree":            tree,
			"dataset":         "none", // same checkout as the release it was copied from
			"checked_out_at":  types.NowDateTime(),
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
	vars, err := app.FindAllRecords("env_vars", dbx.HashExp{"service": svc.Id})
	if err != nil {
		return "The runtime's required variables couldn't be checked."
	}
	have := map[string]*core.Record{}
	for _, v := range vars {
		have[v.GetString("key")] = v
	}
	return unmetRequired(required, func(key string) (string, bool, bool) {
		v := have[key]
		if v == nil {
			return "", false, false
		}
		return envValue(v), v.GetBool("secret"), true
	})
}

// unmetRequiredInputs is unmetRequiredEnv for a set of variables about to be saved.
// A nil value keeps an existing secret's value.
func unmetRequiredInputs(app core.App, svc *core.Record, vars []envVarInput) string {
	required, msg := serviceRequiredEnvs(app, svc)
	if msg != "" || len(required) == 0 {
		return msg
	}
	existing, err := app.FindAllRecords("env_vars", dbx.HashExp{"service": svc.Id})
	if err != nil {
		return "The runtime's required variables couldn't be checked."
	}
	have := map[string]*core.Record{}
	for _, v := range existing {
		have[v.GetString("key")] = v
	}
	incoming := map[string]envVarInput{}
	for _, v := range vars {
		incoming[v.Key] = v
	}
	return unmetRequired(required, func(key string) (string, bool, bool) {
		v, ok := incoming[key]
		if !ok {
			return "", false, false
		}
		if v.Value == nil {
			if cur := have[key]; cur != nil {
				return envValue(cur), v.Secret, true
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
	existing, err := app.FindAllRecords("env_vars", dbx.HashExp{"service": svc.Id})
	if err != nil {
		return "The variables' size couldn't be checked."
	}
	current := map[string]int{}
	for _, r := range existing {
		current[r.GetString("key")] = len(envValue(r))
	}
	size := 0
	for _, v := range vars {
		size += len(v.Key)
		if v.Value != nil {
			size += len(*v.Value)
		} else {
			size += current[v.Key]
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
	err := app.DB().NewQuery(`
		SELECT COALESCE(SUM((LENGTH(e.key) + LENGTH(e.value) + LENGTH(e.secret_value)) * MAX(s.cell_count, 1)), 0) AS load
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
	vars, err := app.FindAllRecords("env_vars", dbx.HashExp{"service": serviceID})
	if err != nil {
		return 0, err
	}
	size := 0
	for _, r := range vars {
		size += len(r.GetString("key")) + len(envValue(r))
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

func envValue(r *core.Record) string {
	if r.GetBool("secret") {
		return r.GetString("secret_value")
	}
	return r.GetString("value")
}

// serviceEnv is the complete environment of a service's process: the runtime's variables,
// then the user's, then the platform's, which always win.
func serviceEnv(app core.App, svc, rel *core.Record, runtimeEnvs map[string]string) (map[string]string, error) {
	env := map[string]string{}
	for k, v := range runtimeEnvs {
		env[k] = v
	}
	vars, err := app.FindAllRecords("env_vars", dbx.HashExp{"service": svc.Id})
	if err != nil {
		return nil, err
	}
	for _, v := range vars {
		env[v.GetString("key")] = envValue(v)
	}
	if port := rel.GetInt("port"); port > 0 {
		env["PORT"] = strconv.Itoa(port)
	}
	env["ANGEL_SERVICE_ID"] = svc.Id
	env["ANGEL_SERVICE_NAME"] = svc.GetString("name")
	env["ANGEL_RELEASE_VERSION"] = strconv.Itoa(rel.GetInt("version"))
	env["ANGEL_GIT_COMMIT"] = rel.GetString("commit_sha")
	return env, nil
}
