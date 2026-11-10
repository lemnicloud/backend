package platform

import (
	"path"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// cleanTargetBinary checks a binary path relative to the working directory and returns
// the path to store. The message is empty when the path is acceptable.
func cleanTargetBinary(raw string) (string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "Add the binary path."
	}
	if len(raw) > 1024 {
		return "", "Must be at most 1024 characters."
	}
	if strings.ContainsRune(raw, 0) || strings.ContainsAny(raw, "\\\n\r") || strings.HasPrefix(raw, "/") {
		return "", "Use a relative path, like bin/server."
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", "The binary path is outside the working directory."
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", "The binary path is outside the working directory."
	}
	return cleaned, ""
}

// binaryUnderSrv is the published file's path relative to /srv.
func binaryUnderSrv(rootDir, target string) string {
	root := strings.Trim(rootDir, "/")
	if root == "" || root == "." {
		return target
	}
	return path.Clean(root + "/" + target)
}

// pathsOverlap reports whether two paths under /srv are the same or one is inside the other.
func pathsOverlap(a, b string) bool {
	a = path.Clean(strings.Trim(a, "/"))
	b = path.Clean(strings.Trim(b, "/"))
	if a == "." || b == "." || a == "" || b == "" {
		return false
	}
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// applyCompiled stores a compiled service's binary path, or clears it. A path on an
// attached volume is refused, because the mount would hide the file.
func applyCompiled(app core.App, r *core.Record) error {
	if !r.GetBool("compiled") {
		r.Set("target_binary", "")
		return nil
	}
	rt, err := app.FindRecordById("runtimes", r.GetString("runtime"))
	if err != nil || !rt.GetBool("compiled_default") {
		return validation.Errors{"compiled": validation.NewError("validation_compiled", "This runtime doesn't deploy a compiled binary.")}
	}
	cleaned, msg := cleanTargetBinary(r.GetString("target_binary"))
	if msg != "" {
		return validation.Errors{"target_binary": validation.NewError("validation_invalid", msg)}
	}
	r.Set("target_binary", cleaned)
	if r.Id == "" {
		return nil
	}
	vols, err := app.FindAllRecords("volumes", dbx.HashExp{"service": r.Id})
	if err != nil {
		return err
	}
	full := binaryUnderSrv(r.GetString("root_dir"), cleaned)
	for _, v := range vols {
		if v.GetString("desired_state") == "deleted" {
			continue
		}
		if pathsOverlap(full, v.GetString("mount_path")) {
			return validation.Errors{"target_binary": validation.NewError("validation_overlap", "The binary path is on a volume, so the running service wouldn't see it.")}
		}
	}
	return nil
}
