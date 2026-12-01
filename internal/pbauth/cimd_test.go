package pbauth

import (
	"encoding/json"
	"testing"
)

func TestCIMDPublicAuth(t *testing.T) {
	for _, test := range []struct {
		name, metadata string
		want           bool
	}{
		{"ChatGPT", `{"token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["none","private_key_jwt"]}`, true},
		{"Claude", `{"token_endpoint_auth_method":"none"}`, true},
		{"methods list only", `{"token_endpoint_auth_methods_supported":["none"]}`, true},
		{"default method", `{}`, true},
		{"legacy JWT only", `{"token_endpoint_auth_method":"private_key_jwt"}`, false},
		{"JWT only", `{"token_endpoint_auth_methods_supported":["private_key_jwt"]}`, false},
		{"legacy method missing from list", `{"token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["none"]}`, false},
		{"empty list", `{"token_endpoint_auth_method":"none","token_endpoint_auth_methods_supported":[]}`, false},
		{"null list", `{"token_endpoint_auth_method":"none","token_endpoint_auth_methods_supported":null}`, false},
		{"malformed list", `{"token_endpoint_auth_method":"none","token_endpoint_auth_methods_supported":"none"}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var document clientDocument
			if err := json.Unmarshal([]byte(test.metadata), &document); err != nil {
				t.Fatal(err)
			}
			if got := document.supportsPublicAuth(); got != test.want {
				t.Errorf("supportsPublicAuth() = %v, want %v", got, test.want)
			}
		})
	}
}
