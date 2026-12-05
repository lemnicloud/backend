package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/mail"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	rv "angelcloud/backend/api/runner/v1"
)

const RPCMaxBytes = 256 << 10

var RPCKey = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]{0,79}$`)

type RPCField struct {
	Type            string            `json:"type"`
	Runtime         string            `json:"runtime,omitempty"`
	PasswordCharset string            `json:"password_charset,omitempty"`
	RandomLength    *int32            `json:"random_length,omitempty"`
	Label           string            `json:"label"`
	Description     string            `json:"description,omitempty"`
	Placeholder     string            `json:"placeholder,omitempty"`
	Required        bool              `json:"required,omitempty"`
	Default         any               `json:"default,omitempty"`
	MinLength       *int32            `json:"min_length,omitempty"`
	MaxLength       *int32            `json:"max_length,omitempty"`
	Minimum         *float64          `json:"minimum,omitempty"`
	Maximum         *float64          `json:"maximum,omitempty"`
	Options         map[string]string `json:"options,omitempty"`
}
type RPCOperationLink struct {
	Label string `json:"label"`
	Path  string `json:"path"`
}
type RPCOperation struct {
	Type        string               `json:"type,omitempty"`
	Link        *RPCOperationLink    `json:"link,omitempty"`
	Hidden      bool                 `json:"hidden,omitempty"`
	Destructive bool                 `json:"destructive,omitempty"`
	Title       string               `json:"title"`
	Description string               `json:"description,omitempty"`
	PostInstall bool                 `json:"post_install,omitempty"`
	Read        bool                 `json:"read,omitempty"`
	Fields      map[string]*RPCField `json:"fields"`
	FieldOrder  []string             `json:"field_order,omitempty"`
	SubmitLabel string               `json:"submit_label,omitempty"`
}
type RPCDescriptor struct {
	Tables         map[string]*RPCTable     `json:"tables,omitempty"`
	TableOrder     []string                 `json:"table_order,omitempty"`
	Protocol       int32                    `json:"protocol"`
	Operations     map[string]*RPCOperation `json:"operations"`
	OperationOrder []string                 `json:"operation_order,omitempty"`
}
type RPCRead struct {
	Protocol int32          `json:"protocol"`
	Values   map[string]any `json:"values"`
	Fields   map[string]struct {
		IsSet bool `json:"is_set"`
	} `json:"fields,omitempty"`
}

// DecodeRPC rejects duplicate keys before decoding into a typed object. This is
// also used at the process boundary; JSON parsers must not disagree on a key.
func DecodeRPC(data []byte, dst any) error {
	if len(data) > RPCMaxBytes {
		return errors.New("RPC document is too large")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 20 {
			return errors.New("RPC document is too deep")
		}
		token, err := d.Token()
		if err != nil {
			return err
		}
		if delim, ok := token.(json.Delim); ok {
			if delim == '{' {
				seen := map[string]bool{}
				for d.More() {
					key, e := d.Token()
					if e != nil {
						return e
					}
					s, ok := key.(string)
					if !ok || seen[s] {
						return errors.New("duplicate JSON key")
					}
					seen[s] = true
					if e = walk(depth + 1); e != nil {
						return e
					}
				}
			} else if delim == '[' {
				for d.More() {
					if e := walk(depth + 1); e != nil {
						return e
					}
				}
			} else {
				return errors.New("invalid JSON")
			}
			_, err = d.Token()
			return err
		}
		return nil
	}
	if err := walk(0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("expected one JSON document")
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(dst)
}
func (d *RPCDescriptor) Validate() error {
	if d == nil || d.Protocol != 1 || len(d.Operations) == 0 && len(d.Tables) == 0 || len(d.Operations) > 32 {
		return errors.New("unsupported RPC descriptor")
	}
	keys := []string{}
	for k, op := range d.Operations {
		keys = append(keys, k)
		if !RPCKey.MatchString(k) || op == nil || op.Title == "" || len(op.Title) > 160 || len(op.Description) > 2000 || len(op.Fields) > 64 {
			return errors.New("invalid operation")
		}
		if err := op.validatePresentation(); err != nil {
			return err
		}
		fields := []string{}
		for key, f := range op.Fields {
			fields = append(fields, key)
			if !RPCKey.MatchString(key) || f == nil || f.Label == "" || len(f.Label) > 160 || len(f.Description) > 2000 {
				return errors.New("invalid field")
			}
			if len(f.Placeholder) > 2000 {
				return errors.New("invalid field placeholder")
			}
			if !slices.Contains([]string{"text", "textarea", "password", "password_random", "email", "url", "integer", "number", "boolean", "select", "multiselect", "service"}, f.Type) {
				return errors.New("unsupported field type")
			}
			if f.Type == "service" {
				if !RPCServiceRuntimeValid(f.Runtime) || len(f.Options) != 0 || f.Default != nil && f.Default != "" {
					return errors.New("invalid service selector metadata")
				}
			} else if f.Runtime != "" {
				return errors.New("runtime is only valid for service fields")
			}
			if f.MinLength != nil && *f.MinLength < 0 || f.MaxLength != nil && *f.MaxLength < 0 || f.MinLength != nil && f.MaxLength != nil && *f.MinLength > *f.MaxLength {
				return errors.New("invalid length bounds")
			}
			if f.Minimum != nil && f.Maximum != nil && *f.Minimum > *f.Maximum {
				return errors.New("invalid number bounds")
			}
			if len(f.Options) > 128 {
				return errors.New("too many choices")
			}
			if (f.Type == "select" || f.Type == "multiselect") && len(f.Options) == 0 {
				return errors.New("choices required")
			}
			if f.IsPassword() && f.Default != nil {
				return errors.New("password defaults are forbidden")
			}
			if f.Type == "password_random" {
				charset := map[rune]bool{}
				if !utf8.ValidString(f.PasswordCharset) || len(f.PasswordCharset) > 4096 {
					return errors.New("invalid password charset")
				}
				for _, c := range f.PasswordCharset {
					if c == 0 {
						return errors.New("invalid password charset")
					}
					charset[c] = true
				}
				if len(charset) < 2 || len(charset) > 256 {
					return errors.New("password_random needs 2 to 256 distinct charset characters")
				}
				if f.MaxLength != nil && *f.MaxLength < 1 || f.MinLength != nil && *f.MinLength > 1024 {
					return errors.New("unsupported generated password length")
				}
				if f.RandomLength != nil {
					length := *f.RandomLength
					if length < 1 || length > 1024 || f.MinLength != nil && length < *f.MinLength || f.MaxLength != nil && length > *f.MaxLength {
						return errors.New("random_length must fit the password length bounds and be between 1 and 1024")
					}
				}
			} else if f.PasswordCharset != "" || f.RandomLength != nil {
				return errors.New("password_charset and random_length are only valid for password_random")
			}
			if f.Default != nil {
				if err := f.validatePrefill(f.Default); err != nil {
					return fmt.Errorf("invalid default for %s", key)
				}
			}
		}
		if !validOrder(op.FieldOrder, fields) {
			return errors.New("invalid field order")
		}
	}
	if !validOrder(d.OperationOrder, keys) {
		return errors.New("invalid operation order")
	}
	return d.validateTables()
}
func validOrder(order, keys []string) bool {
	if len(order) == 0 {
		return true
	}
	if len(order) != len(keys) {
		return false
	}
	seen := map[string]bool{}
	for _, k := range order {
		if seen[k] || !slices.Contains(keys, k) {
			return false
		}
		seen[k] = true
	}
	return true
}
func (f *RPCField) IsPassword() bool {
	return f != nil && (f.Type == "password" || f.Type == "password_random")
}

// Defaults and reads may reference frontend context. Execution always validates
// the real submitted value instead, using validate without template expansion.
func (f *RPCField) validatePrefill(value any) error {
	if s, ok := value.(string); ok && (f.Type == "text" || f.Type == "textarea" || f.Type == "url") && strings.Contains(s, "{url}") {
		return f.validate(strings.ReplaceAll(s, "{url}", "https://service.namespace.example"))
	}
	return f.validate(value)
}

func (r *RPCRead) Validate(op *RPCOperation) error {
	if r.Protocol != 1 || op == nil || op.Type == "message" || op.Hidden || !op.Read {
		return errors.New("invalid form read")
	}
	for key, value := range r.Values {
		f := op.Fields[key]
		if f == nil || f.IsPassword() {
			return errors.New("invalid current-value field")
		}
		if err := f.validatePrefill(value); err != nil {
			return fmt.Errorf("%s: %s", key, err)
		}
	}
	for key := range r.Fields {
		if f := op.Fields[key]; f == nil || !f.IsPassword() {
			return errors.New("invalid secret presence field")
		}
	}
	return nil
}

func (f *RPCField) validate(value any) error {
	if value == nil {
		if f.Required {
			return errors.New("required")
		}
		return nil
	}
	switch f.Type {
	case "boolean":
		if _, ok := value.(bool); !ok {
			return errors.New("expected boolean")
		}
	case "number", "integer":
		n, ok := value.(float64)
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) || f.Type == "integer" && math.Trunc(n) != n {
			return errors.New("expected number")
		}
		if f.Minimum != nil && n < *f.Minimum || f.Maximum != nil && n > *f.Maximum {
			return errors.New("outside permitted range")
		}
	case "multiselect":
		list, ok := value.([]any)
		if !ok {
			return errors.New("expected choices")
		}
		seen := map[string]bool{}
		for _, v := range list {
			s, ok := v.(string)
			if !ok || seen[s] {
				return errors.New("invalid choice")
			}
			if _, ok = f.Options[s]; !ok {
				return errors.New("invalid choice")
			}
			seen[s] = true
		}
	default:
		s, ok := value.(string)
		if !ok {
			return errors.New("expected text")
		}
		n := int32(utf8.RuneCountInString(s))
		if f.Required && s == "" {
			return errors.New("required")
		}
		if f.MinLength != nil && n < *f.MinLength || f.MaxLength != nil && n > *f.MaxLength || len(s) > 65536 {
			return errors.New("invalid text length")
		}
		if s != "" && f.Type == "service" && !RPCServiceEndpointValid(s) {
			return errors.New("invalid service endpoint")
		}
		if s != "" && f.Type == "email" {
			a, e := mail.ParseAddress(s)
			if e != nil || a.Address != s {
				return errors.New("invalid email")
			}
		}
		if s != "" && f.Type == "url" {
			u, e := url.Parse(s)
			if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				return errors.New("invalid URL")
			}
		}
		if f.Type == "select" {
			if _, ok := f.Options[s]; !ok {
				return errors.New("invalid choice")
			}
		}
	}
	return nil
}

// fromString converts a string to the field's type, so a client that only has text, such as
// a command-line flag, can send booleans, numbers, and choices. A string that doesn't parse
// is kept, and validation reports it.
func (f *RPCField) fromString(s string) any {
	switch f.Type {
	case "boolean":
		if b, err := strconv.ParseBool(strings.TrimSpace(s)); err == nil {
			return b
		}
	case "number", "integer":
		if n, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return n
		}
	case "multiselect":
		list := []any{}
		for _, part := range strings.Split(s, ",") {
			if part = strings.TrimSpace(part); part != "" {
				list = append(list, part)
			}
		}
		return list
	}
	return s
}

// ValidateValues checks values against the operation's fields. It converts string values to
// their field's type in place first; see fromString.
func (o *RPCOperation) ValidateValues(values map[string]any) error {
	if o.Type == "message" {
		return errors.New("message operations cannot execute")
	}
	for key, v := range values {
		f := o.Fields[key]
		if f == nil {
			return errors.New("unknown field")
		}
		if s, ok := v.(string); ok {
			values[key] = f.fromString(s)
		}
	}
	for key, f := range o.Fields {
		v, ok := values[key]
		if !ok {
			if f.Required {
				return fmt.Errorf("%s: required", key)
			}
			continue
		}
		if err := f.validate(v); err != nil {
			return fmt.Errorf("%s: %s", key, err)
		}
	}
	return nil
}
func (d *RPCDescriptor) Hash() string {
	b, _ := json.Marshal(d)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func RPCValueToProto(v any) *rv.RPCValue {
	p := &rv.RPCValue{}
	switch x := v.(type) {
	case nil:
		p.Value = &rv.RPCValue_Null{Null: true}
	case string:
		p.Value = &rv.RPCValue_Text{Text: x}
	case bool:
		p.Value = &rv.RPCValue_Boolean{Boolean: x}
	case float64:
		p.Value = &rv.RPCValue_Number{Number: x}
	case []any:
		a := []string{}
		for _, v := range x {
			a = append(a, v.(string))
		}
		p.Value = &rv.RPCValue_Strings{Strings: &rv.RPCStrings{Values: a}}
	}
	return p
}
func RPCValueFromProto(v *rv.RPCValue) any {
	if v == nil {
		return nil
	}
	switch x := v.Value.(type) {
	case *rv.RPCValue_Text:
		return x.Text
	case *rv.RPCValue_Boolean:
		return x.Boolean
	case *rv.RPCValue_Number:
		return x.Number
	case *rv.RPCValue_Strings:
		a := []any{}
		for _, s := range x.Strings.Values {
			a = append(a, s)
		}
		return a
	}
	return nil
}
func RPCValuesToProto(values map[string]any) map[string]*rv.RPCValue {
	m := map[string]*rv.RPCValue{}
	for k, v := range values {
		m[k] = RPCValueToProto(v)
	}
	return m
}
func RPCValuesFromProto(values map[string]*rv.RPCValue) map[string]any {
	m := map[string]any{}
	for k, v := range values {
		m[k] = RPCValueFromProto(v)
	}
	return m
}
func (d *RPCDescriptor) Proto() *rv.RPCDescriptor {
	p := &rv.RPCDescriptor{Protocol: d.Protocol, OperationOrder: d.OperationOrder, Operations: map[string]*rv.RPCOperation{}}
	for k, o := range d.Operations {
		op := &rv.RPCOperation{Title: o.Title, Description: o.Description, PostInstall: o.PostInstall, Read: o.Read, FieldOrder: o.FieldOrder, SubmitLabel: o.SubmitLabel, Type: o.Type, Hidden: o.Hidden, Destructive: o.Destructive, Fields: map[string]*rv.RPCField{}}
		if o.Link != nil {
			op.Link = &rv.RPCOperationLink{Label: o.Link.Label, Path: o.Link.Path}
		}
		for key, f := range o.Fields {
			v := &rv.RPCField{Type: f.Type, Runtime: f.Runtime, Label: f.Label, Description: f.Description, Placeholder: f.Placeholder, Required: f.Required, MinLength: f.MinLength, MaxLength: f.MaxLength, Minimum: f.Minimum, Maximum: f.Maximum, Options: f.Options, PasswordCharset: f.PasswordCharset, RandomLength: f.RandomLength}
			if f.Default != nil {
				v.Default = RPCValueToProto(f.Default)
			}
			op.Fields[key] = v
		}
		p.Operations[k] = op
	}
	p.Tables = tablesToProto(d.Tables)
	p.TableOrder = d.TableOrder
	return p
}
func RPCDescriptorFromProto(p *rv.RPCDescriptor) *RPCDescriptor {
	if p == nil {
		return nil
	}
	d := &RPCDescriptor{Protocol: p.Protocol, OperationOrder: p.OperationOrder, Operations: map[string]*RPCOperation{}}
	for k, o := range p.Operations {
		op := &RPCOperation{Title: o.Title, Description: o.Description, PostInstall: o.PostInstall, Read: o.Read, FieldOrder: o.FieldOrder, SubmitLabel: o.SubmitLabel, Type: o.Type, Hidden: o.Hidden, Destructive: o.Destructive, Fields: map[string]*RPCField{}}
		if o.Link != nil {
			op.Link = &RPCOperationLink{Label: o.Link.Label, Path: o.Link.Path}
		}
		for key, f := range o.Fields {
			op.Fields[key] = &RPCField{Type: f.Type, Runtime: f.Runtime, Label: f.Label, Description: f.Description, Placeholder: f.Placeholder, Required: f.Required, Default: RPCValueFromProto(f.Default), MinLength: f.MinLength, MaxLength: f.MaxLength, Minimum: f.Minimum, Maximum: f.Maximum, Options: f.Options, PasswordCharset: f.PasswordCharset, RandomLength: f.RandomLength}
		}
		d.Operations[k] = op
	}
	d.Tables = tablesFromProto(p.Tables)
	d.TableOrder = p.TableOrder
	return d
}

// Service fields carry an address only; runtime filters apply to discovered choices.
var serviceRuntimePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,79}$`)
var endpointLabelPattern = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func RPCServiceRuntimeValid(s string) bool { return s == "" || serviceRuntimePattern.MatchString(s) }
func RPCServiceEndpointValid(s string) bool {
	host, port, err := net.SplitHostPort(s)
	if err != nil || host == "" || len(port) == 0 || port[0] == '0' {
		return false
	}
	for _, c := range port {
		if c < '0' || c > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return false
	}
	if strings.HasPrefix(s, "[") {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && ip.Zone() == ""
	}
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if !endpointLabelPattern.MatchString(label) {
			return false
		}
	}
	return true
}
func (d *RPCDescriptor) HasServiceFields() bool {
	for _, op := range d.Operations {
		for _, f := range op.Fields {
			if f.Type == "service" {
				return true
			}
		}
	}
	return false
}
