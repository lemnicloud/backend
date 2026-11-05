package api

import (
	"encoding/json"
	"testing"
)

func TestParseRuntimeOwner(t *testing.T) {
	for _, tc := range []struct{ raw, user, group string }{
		{"", "", ""}, {"null", "", ""}, {"1000", "1000", ""}, {`"1000"`, "1000", ""}, {`"1000:1000"`, "1000", "1000"}, {`"svc"`, "svc", ""}, {`"root"`, "root", ""}, {`"svc:svc"`, "svc", "svc"},
		{`"svc:wheel"`, "svc", "wheel"}, {`"root:0"`, "root", "0"}, {"0", "0", ""},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			user, group, e := ParseRuntimeOwner(json.RawMessage(tc.raw))
			if e != nil || user != tc.user || group != tc.group {
				t.Fatalf("%q: %q %q %v", tc.raw, user, group, e)
			}
		})
	}
	for _, raw := range []string{`true`, `{}`, `[]`, `-1`, `1000.5`, `1e3`, `2147483648`, `""`, `"-1"`, `"1000:"`, `":1000"`, `"svc:1000:0"`, `"svc name"`, `"svc;id"`, `"/etc/passwd"`} {
		if _, _, e := ParseRuntimeOwner(json.RawMessage(raw)); e == nil {
			t.Errorf("accepted invalid owner %s", raw)
		}
	}
}
