package api

import "testing"

func TestRPCServiceFieldContract(t *testing.T) {
	d := &RPCDescriptor{Protocol: 1, Operations: map[string]*RPCOperation{"connect": {Title: "Check database", Fields: map[string]*RPCField{"database": {Type: "service", Runtime: "mariadb", Label: "Database", Required: true}}}}}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := RPCDescriptorFromProto(d.Proto()); got.Hash() != d.Hash() || got.Validate() != nil || got.Operations["connect"].Fields["database"].Runtime != "mariadb" {
		t.Fatal("service metadata lost in transport")
	}
	op := d.Operations["connect"]
	for _, endpoint := range []string{"db.default.internal:3306", "a.b.internal:1", "db-1.net-2.internal:65535", "localhost:3306", "db.example.com:3306", "192.0.2.1:5432", "[2001:db8::1]:3306", "[::ffff:192.0.2.1]:3306"} {
		if err := op.ValidateValues(map[string]any{"database": endpoint}); err != nil {
			t.Fatal(endpoint, err)
		}
	}
	for _, value := range []any{nil, "", "db.default.internal:0", "db.default.internal:65536", "db.default.internal:03306", "[not-ip]:3306", "[::1%eth0]:3306", "db:123456", "db:3306\n", "db:33 06", "http://db.default.internal:3306", "db.x.internal:3306/path", "-db.x.internal:3306", map[string]any{"host": "db"}, []any{"db"}} {
		if op.ValidateValues(map[string]any{"database": value}) == nil {
			t.Fatalf("accepted %#v", value)
		}
	}
	f := op.Fields["database"]
	f.Required = false
	for _, value := range []any{nil, ""} {
		if op.ValidateValues(map[string]any{"database": value}) != nil {
			t.Fatal("optional empty rejected")
		}
	}
	old := d.Hash()
	f.Runtime = "postgresql"
	if d.Hash() == old {
		t.Fatal("runtime omitted from hash")
	}
	for _, field := range []*RPCField{{Type: "text", Label: "Bad", Runtime: "mariadb"}, {Type: "service", Label: "Bad", Runtime: "../mariadb"}, {Type: "service", Label: "Bad", Default: "db.default.internal:3306"}, {Type: "service", Label: "Bad", Options: map[string]string{"one": "One"}}} {
		op.Fields["database"] = field
		if d.Validate() == nil {
			t.Fatalf("accepted invalid metadata %#v", field)
		}
	}
}
