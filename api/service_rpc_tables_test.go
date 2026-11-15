package api

import (
	rv "angelcloud/backend/api/runner/v1"
	"encoding/json"
	"google.golang.org/protobuf/proto"
	"os"
	"testing"
)

func tableFixture(t *testing.T) *RPCDescriptor {
	t.Helper()
	b, e := os.ReadFile("../../runtime-assets/catalog/postgresql/rootfs/usr/local/share/angelcloud/postgresql/descriptor.json")
	if os.IsNotExist(e) {
		t.Skip("runtime catalog unavailable")
	}
	if e != nil {
		t.Fatal(e)
	}
	var d RPCDescriptor
	if e = DecodeRPC(b, &d); e != nil {
		t.Fatal(e)
	}
	if e = d.Validate(); e != nil {
		t.Fatal(e)
	}
	return &d
}
func TestRPCTableTransportAndContexts(t *testing.T) {
	d := tableFixture(t)
	b, e := proto.Marshal(d.Proto())
	if e != nil {
		t.Fatal(e)
	}
	var p rv.RPCDescriptor
	if e = proto.Unmarshal(b, &p); e != nil {
		t.Fatal(e)
	}
	if got := RPCDescriptorFromProto(&p); got.Validate() != nil || got.Hash() != d.Hash() {
		t.Fatal("table descriptor changed over protobuf")
	}
	row := &RPCTableRow{ID: "42", Revision: "rev", Values: map[string]any{"username": "bound_identity_canary", "superuser": false, "connection_limit": float64(-1)}, Actions: map[string]*rv.RPCAvailability{"password.change": {Available: true}, "user.delete": {Available: true}}}
	c := &RPCInvocationContext{Table: "users", Action: "password.change", RowKey: "42", RowRevision: "rev"}
	values := map[string]any{"password": "secret_canary"}
	merged, e := d.ResolveValues(c.Action, c, values, row)
	if e != nil || merged["username"] != "bound_identity_canary" || values["username"] != nil {
		t.Fatal("binding failed", e)
	}
	if _, e = d.ResolveValues(c.Action, nil, values, nil); e == nil {
		t.Fatal("context-free table operation accepted")
	}
	if _, e = d.ResolveValues(c.Action, c, map[string]any{"username": "attacker", "password": "secret_canary"}, row); e == nil {
		t.Fatal("binding override accepted")
	}
	old := c.Hash()
	c.RowRevision = "changed"
	if c.Hash() == old {
		t.Fatal("context hash ignored revision")
	}
	if _, e = d.ResolveValues(c.Action, c, values, row); e == nil {
		t.Fatal("stale row accepted")
	}
	c.RowRevision = "rev"
	row.Actions[c.Action].Available = false
	if _, e = d.ResolveValues(c.Action, c, values, row); e == nil {
		t.Fatal("unavailable row accepted")
	}
	c.RowKey = ""
	c.RowRevision = ""
	if _, e = d.ContextAction("password.change", c); e == nil {
		t.Fatal("row action used as header action")
	}
	c.Action = "user.create"
	if _, e = d.ResolveValues(c.Action, c, map[string]any{"username": "app", "password": "test_password"}, nil); e != nil {
		t.Fatal(e)
	}
}
func TestRPCTableValidation(t *testing.T) {
	d := tableFixture(t)
	row := &RPCTableRow{ID: "42", Revision: "r", Values: map[string]any{"username": "app", "superuser": false, "connection_limit": float64(-1)}, Actions: map[string]*rv.RPCAvailability{"password.change": {Available: true}}}
	page := &RPCTableRead{Protocol: 1, Rows: []*RPCTableRow{row}}
	table := d.Tables["users"]
	if e := page.Validate(table, RPCTableQuery{}); e != nil {
		t.Fatal(e)
	}
	page.Rows = append(page.Rows, row)
	if page.Validate(table, RPCTableQuery{}) == nil {
		t.Fatal("duplicate row ID accepted")
	}
	page.Rows = page.Rows[:1]
	row.Values["password"] = "leak"
	if page.Validate(table, RPCTableQuery{}) == nil {
		t.Fatal("unknown secret column accepted")
	}
	delete(row.Values, "password")
	row.Values["superuser"] = []any{"invalid"}
	if page.Validate(table, RPCTableQuery{}) == nil {
		t.Fatal("non-scalar cell accepted")
	}
	for _, q := range []RPCTableQuery{{Limit: 101}, {Limit: -1}, {RowKey: "42", Cursor: "cursor"}, {RowKey: "42", Limit: 1}} {
		if q.Validate() == nil {
			t.Fatal("bad query accepted", q)
		}
	}
	table.Columns["secret"] = &RPCTableColumn{Label: "Secret", Type: "password"}
	if d.Validate() == nil {
		t.Fatal("password column accepted")
	}
	d = tableFixture(t)
	d.Operations["user.create"].PostInstall = true
	if d.Validate() == nil {
		t.Fatal("table-only post-install accepted")
	}
	d = tableFixture(t)
	delete(d.Tables["users"].Actions, "user.create")
	if d.Validate() == nil {
		t.Fatal("unreachable table-only operation accepted")
	}
	d = tableFixture(t)
	d.Tables["users"].RowActions["password.change"].Bind["password"] = "username"
	if d.Validate() == nil {
		t.Fatal("secret bound to row accepted")
	}
}
func TestRPCLegacyDescriptorHasNoTableMetadata(t *testing.T) {
	raw := []byte(`{"protocol":1,"operations":{"ping":{"title":"Ping","fields":{}}}}`)
	var d RPCDescriptor
	if DecodeRPC(raw, &d) != nil || d.Validate() != nil {
		t.Fatal("legacy descriptor rejected")
	}
	encoded, _ := json.Marshal(d)
	if string(encoded) != string(raw) {
		t.Fatalf("legacy canonical JSON changed: %s", encoded)
	}
	if RPCDescriptorFromProto(d.Proto()).Hash() != d.Hash() {
		t.Fatal("legacy transport hash changed")
	}
}
