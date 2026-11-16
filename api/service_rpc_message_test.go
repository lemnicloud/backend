package api

import (
	"os"
	"testing"

	rv "angelcloud/backend/api/runner/v1"
	"google.golang.org/protobuf/proto"
)

func messageDescriptor() *RPCDescriptor {
	return &RPCDescriptor{Protocol: 1, Operations: map[string]*RPCOperation{"setup.open": {Type: "message", Title: "Finish setup", Description: "Open the application", PostInstall: true, Link: &RPCOperationLink{Label: "Open setup", Path: "/setup"}}}}
}
func TestRPCMessageDescriptorAndTransport(t *testing.T) {
	d := messageDescriptor()
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	data, err := proto.Marshal(d.Proto())
	if err != nil {
		t.Fatal(err)
	}
	var p rv.RPCDescriptor
	if err = proto.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	got := RPCDescriptorFromProto(&p)
	if got.Validate() != nil || got.Hash() != d.Hash() {
		t.Fatal("message changed over typed transport")
	}
	if err := d.Operations["setup.open"].ValidateValues(map[string]any{}); err == nil {
		t.Fatal("message accepted execution values")
	}
	for _, change := range []func(*RPCOperation){func(o *RPCOperation) { o.Hidden = true }, func(o *RPCOperation) { o.Read = true }, func(o *RPCOperation) { o.Destructive = true }, func(o *RPCOperation) { o.Type = "unknown" }, func(o *RPCOperation) { o.Link = nil }, func(o *RPCOperation) { o.Fields = map[string]*RPCField{"email": {Type: "email", Label: "Email"}} }, func(o *RPCOperation) { o.Type = "form" }} {
		bad := messageDescriptor()
		change(bad.Operations["setup.open"])
		if bad.Validate() == nil {
			t.Fatal("invalid message descriptor accepted")
		}
	}
}
func TestRPCMessagePaths(t *testing.T) {
	for _, p := range []string{"/setup", "/", "/setup?mode=first#admin"} {
		if !ValidRPCServicePath(p) {
			t.Fatal("unexpected path validation", p)
		}
	}
	for _, p := range []string{"", "/setup/hello%20world", "https://evil.test/setup", "//evil.test", "/\\evil.test", "/%2fevil.test", "/%5cevil.test", "/setup\n", "/setup%0d%0a", "/%ff", "/%zz"} {
		if ValidRPCServicePath(p) {
			t.Fatal("unsafe path accepted", p)
		}
	}
}

func TestCatalogPocketIDMessage(t *testing.T) {
	data, err := os.ReadFile("../../runtime-assets/catalog/pocketid/rootfs/usr/local/share/angelcloud/pocketid/descriptor.json")
	if os.IsNotExist(err) {
		t.Skip("runtime catalog not checked out")
	}
	if err != nil {
		t.Fatal(err)
	}
	var d RPCDescriptor
	if err = DecodeRPC(data, &d); err != nil {
		t.Fatal(err)
	}
	if err = d.Validate(); err != nil {
		t.Fatal(err)
	}
	got := RPCDescriptorFromProto(d.Proto())
	if got.Validate() != nil || got.Hash() != d.Hash() {
		t.Fatal("catalog message changed during transport")
	}
}
