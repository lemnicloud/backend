package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// RuntimeFile is installed into the template before setup_commands execute.
// Owner is optional and accepts a JSON integer UID or a user[:group] string.
type RuntimeFile struct {
	Path     string          `json:"path"`
	Contents string          `json:"contents"`
	Mode     string          `json:"mode"`
	Owner    json.RawMessage `json:"owner,omitempty"`
}

// ParseRuntimeOwner validates syntax only. Names must be resolved against the
// template's account files, never the runner host. An omitted group means -1
// (preserve group), matching chown's ordinary user-only semantics.
func ParseRuntimeOwner(raw json.RawMessage) (user, group string, err error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", "", nil
	}
	var value string
	if raw[0] == '"' {
		if e := json.Unmarshal(raw, &value); e != nil {
			return "", "", fmt.Errorf("owner must be a UID or user[:group]")
		}
	} else {
		value = string(raw)
		if _, e := strconv.ParseUint(value, 10, 31); e != nil {
			return "", "", fmt.Errorf("owner must be an integer UID or a user[:group] string")
		}
	}
	parts := strings.Split(value, ":")
	if len(parts) > 2 || len(parts) == 0 {
		return "", "", fmt.Errorf("use user or user:group")
	}
	for _, part := range parts {
		if !validOwnerPart(part) {
			return "", "", fmt.Errorf("use a nonnegative 31-bit ID or an account name for owner/group")
		}
	}
	if len(parts) == 2 {
		group = parts[1]
	}
	return parts[0], group, nil
}
func validOwnerPart(part string) bool {
	if part == "" || len(part) > 32 {
		return false
	}
	numeric := true
	for _, c := range part {
		if c < '0' || c > '9' {
			numeric = false
			break
		}
	}
	if numeric {
		_, e := strconv.ParseUint(part, 10, 31)
		return e == nil
	}
	for i, c := range part {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' {
			continue
		}
		if i > 0 && (c >= '0' && c <= '9' || c == '.' || c == '-' || c == '$' && i == len(part)-1) {
			continue
		}
		return false
	}
	return true
}
