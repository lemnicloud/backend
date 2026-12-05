package api

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestRPCRejectsAmbiguousDocuments(t *testing.T) {
	for _, s := range []string{`{"x":1,"x":2}`, `{"x":{"y":1,"y":2}}`, `{} {}`, `{"x":NaN}`} {
		var v map[string]any
		if DecodeRPC([]byte(s), &v) == nil {
			t.Fatal("accepted", s)
		}
	}
}
func TestRPCFieldsAndTypedTransport(t *testing.T) {
	raw := []byte(`{"protocol":1,"operations":{"settings":{"title":"Settings","fields":{"enabled":{"type":"boolean","label":"Enabled","required":true,"default":false},"count":{"type":"integer","label":"Count","minimum":0},"roles":{"type":"multiselect","label":"Roles","options":{"editor":"Editor"}},"password":{"type":"password","label":"Password"}}}}}`)
	var d RPCDescriptor
	if err := DecodeRPC(raw, &d); err != nil {
		t.Fatal(err)
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	_ = json.Unmarshal([]byte(`{"enabled":false,"count":0,"roles":["editor"]}`), &values)
	if err := d.Operations["settings"].ValidateValues(values); err != nil {
		t.Fatal(err)
	}
	if got := RPCDescriptorFromProto(d.Proto()); got.Validate() != nil || got.Hash() != d.Hash() {
		t.Fatal("descriptor changed across protobuf")
	}
	// Text from a command line converts to the field's type.
	values = map[string]any{"enabled": "false", "count": "3", "roles": "editor"}
	if err := d.Operations["settings"].ValidateValues(values); err != nil || values["enabled"] != false || values["count"] != 3.0 || len(values["roles"].([]any)) != 1 {
		t.Fatalf("string values: %v %#v", err, values)
	}
	for _, bad := range []string{`{"enabled":"maybe"}`, `{"enabled":true,"count":"many"}`, `{"enabled":true,"count":1.5}`, `{"enabled":true,"roles":["unknown"]}`, `{"enabled":true,"extra":"x"}`, `{"count":0}`} {
		_ = json.Unmarshal([]byte(bad), &values)
		if d.Operations["settings"].ValidateValues(values) == nil {
			t.Fatal("accepted", bad)
		}
		values = nil
	}
	d.Operations["settings"].Fields["password"].Default = "secret"
	if d.Validate() == nil {
		t.Fatal("password default allowed")
	}
}

func TestRPCRandomPasswordDescriptor(t *testing.T) {
	min, max, length := int32(12), int32(72), int32(32)
	f := &RPCField{Type: "password_random", Label: "Password", PasswordCharset: "abcABC123!@", Required: true, MinLength: &min, MaxLength: &max, RandomLength: &length}
	d := &RPCDescriptor{Protocol: 1, Operations: map[string]*RPCOperation{"create": {Title: "Create", Fields: map[string]*RPCField{"password": f}}}}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	roundtrip := RPCDescriptorFromProto(d.Proto())
	if roundtrip.Hash() != d.Hash() || roundtrip.Operations["create"].Fields["password"].PasswordCharset != f.PasswordCharset || *roundtrip.Operations["create"].Fields["password"].RandomLength != length {
		t.Fatal("password charset lost over transport")
	}
	if !f.IsPassword() {
		t.Fatal("random password not treated as a secret")
	}
	// Charset controls generation, not what a user may type into a password field.
	if err := d.Operations["create"].ValidateValues(map[string]any{"password": "manually typed outside the generator alphabet"}); err != nil {
		t.Fatal(err)
	}
	for _, charset := range []string{"", "aaaa", "ab\x00"} {
		f.PasswordCharset = charset
		if d.Validate() == nil {
			t.Fatalf("invalid charset accepted: %q", charset)
		}
	}
	f.PasswordCharset = "abcABC123!@"
	for _, bad := range []int32{0, -1, 8, 73, 1025} {
		f.RandomLength = &bad
		if d.Validate() == nil {
			t.Fatalf("invalid random_length accepted: %d", bad)
		}
	}
	f.RandomLength = &length
	f.Default = "secret"
	if d.Validate() == nil {
		t.Fatal("random password default allowed")
	}
}

func TestPocketBaseRandomPasswordDescriptor(t *testing.T) {
	raw, err := os.ReadFile("../../runtime-assets/catalog/pocketbase/rootfs/usr/local/share/angelcloud/pocketbase/descriptor.json")
	if os.IsNotExist(err) {
		t.Skip("runtime-assets catalog not checked out beside backend")
	}
	if err != nil {
		t.Fatal(err)
	}
	var d RPCDescriptor
	if err = DecodeRPC(raw, &d); err != nil {
		t.Fatal(err)
	}
	if err = d.Validate(); err != nil {
		t.Fatal(err)
	}
	f := d.Operations["superuser.create"].Fields["password"]
	if f.RandomLength == nil || *f.RandomLength != 20 {
		t.Fatal("PocketBase generation length not set")
	}
	if f.Type != "password_random" {
		t.Fatal("PocketBase does not offer generated passwords")
	}
	for _, c := range "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789" {
		if !strings.ContainsRune(f.PasswordCharset, c) {
			t.Fatal("missing character class member")
		}
	}
	if !strings.ContainsAny(f.PasswordCharset, "!@#$%^&*()-_=+[]{}:,.?") {
		t.Fatal("symbols missing")
	}
}

func TestPostgreSQLSetupDescriptor(t *testing.T) {
	raw, err := os.ReadFile("../../runtime-assets/catalog/postgresql/rootfs/usr/local/share/angelcloud/postgresql/descriptor.json")
	if os.IsNotExist(err) {
		t.Skip("runtime-assets catalog not checked out beside backend")
	}
	if err != nil {
		t.Fatal(err)
	}
	var d RPCDescriptor
	if err = DecodeRPC(raw, &d); err != nil {
		t.Fatal(err)
	}
	if err = d.Validate(); err != nil {
		t.Fatal(err)
	}
	op := d.Operations["admin.password"]
	if op == nil || !op.PostInstall || len(op.Fields) != 1 || op.Fields["password"] == nil || op.Title != "Set admin password" {
		t.Fatal("PostgreSQL password action must only customize the password")
	}
	if err = op.ValidateValues(map[string]any{"password": "example-generated-password12!"}); err != nil {
		t.Fatal(err)
	}
	if RPCDescriptorFromProto(d.Proto()).Hash() != d.Hash() {
		t.Fatal("PostgreSQL descriptor changed across transport")
	}
	if op.ValidateValues(map[string]any{"username": "custom", "password": "example-generated-password12!"}) == nil {
		t.Fatal("removed username customization accepted")
	}
	op.Fields["password"].Placeholder = strings.Repeat("x", 2001)
	if d.Validate() == nil {
		t.Fatal("unbounded placeholder accepted")
	}
}

func TestMariaDBPasswordDescriptor(t *testing.T) {
	raw, err := os.ReadFile("../../runtime-assets/catalog/mariadb/rootfs/usr/local/share/angelcloud/mariadb/descriptor.json")
	if os.IsNotExist(err) {
		t.Skip("runtime-assets catalog not checked out beside backend")
	}
	if err != nil {
		t.Fatal(err)
	}
	var d RPCDescriptor
	if err = DecodeRPC(raw, &d); err != nil {
		t.Fatal(err)
	}
	if err = d.Validate(); err != nil {
		t.Fatal(err)
	}
	op := d.Operations["admin.password"]
	if op == nil || !op.PostInstall || len(op.Fields) != 1 || op.Fields["password"] == nil || op.Title != "Set admin password" {
		t.Fatal("MariaDB must expose a reusable password-only action")
	}
	field := op.Fields["password"]
	if field.Type != "password_random" || field.RandomLength == nil || *field.RandomLength != 20 || !strings.Contains(op.Description, "root administrator") {
		t.Fatal("MariaDB root password metadata missing")
	}
	if err = op.ValidateValues(map[string]any{"password": "example-generated-password12!"}); err != nil {
		t.Fatal(err)
	}
	if op.ValidateValues(map[string]any{}) == nil {
		t.Fatal("missing password accepted")
	}
	if op.ValidateValues(map[string]any{"username": "custom", "password": "example-generated-password12!"}) == nil {
		t.Fatal("username customization accepted")
	}
	if RPCDescriptorFromProto(d.Proto()).Hash() != d.Hash() {
		t.Fatal("MariaDB descriptor changed across transport")
	}
}
