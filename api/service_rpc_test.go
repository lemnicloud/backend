package api

import (
	"encoding/json"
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
	for _, bad := range []string{`{"enabled":"false"}`, `{"enabled":true,"count":1.5}`, `{"enabled":true,"roles":["unknown"]}`, `{"enabled":true,"extra":"x"}`, `{"count":0}`} {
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
