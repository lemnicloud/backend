package api

import "testing"

func TestRPCURLPrefillTemplates(t *testing.T) {
	op := &RPCOperation{Title: "Connect", Read: true, Fields: map[string]*RPCField{
		"url":      {Type: "url", Label: "Site URL", Required: true, Default: "{url}"},
		"note":     {Type: "text", Label: "Instructions", Default: "Visit {url}/setup"},
		"password": {Type: "password", Label: "Password"},
	}}
	d := &RPCDescriptor{Protocol: 1, Operations: map[string]*RPCOperation{"connect": op}}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	transport := RPCDescriptorFromProto(d.Proto())
	if transport.Hash() != d.Hash() || transport.Validate() != nil || transport.Operations["connect"].Fields["url"].Default != "{url}" {
		t.Fatal("template changed during transport")
	}
	for _, values := range []map[string]any{{}, {"url": "{url}"}, {"url": "{url}/setup"}, {"url": "https://custom.example.test"}} {
		if err := (&RPCRead{Protocol: 1, Values: values}).Validate(op); err != nil {
			t.Fatal(err)
		}
	}
	for _, values := range []map[string]any{{"url": ""}, {"url": nil}, {"url": "{unknown}"}, {"url": "javascript:{url}"}, {"password": "secret"}, {"extra": "{url}"}} {
		if (&RPCRead{Protocol: 1, Values: values}).Validate(op) == nil {
			t.Fatal("invalid prefill accepted")
		}
	}
	if op.ValidateValues(map[string]any{"url": "{url}"}) == nil || op.ValidateValues(map[string]any{}) == nil {
		t.Fatal("template support relaxed invocation validation")
	}
	if err := op.ValidateValues(map[string]any{"url": "https://app.personal.example"}); err != nil {
		t.Fatal(err)
	}
	op.Fields["password"].Default = "{url}"
	if d.Validate() == nil {
		t.Fatal("secret template default allowed")
	}
}
