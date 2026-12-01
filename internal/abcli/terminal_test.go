package abcli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTerminalCommand(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" ||
			r.URL.RequestURI() != "/api/collections/services/records?perPage=5&skipTotal=false" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.RequestURI())
		}
		io.WriteString(w, `{"items":[]}`)
	}))
	defer server.Close()

	for _, test := range []struct {
		name      string
		args      []string
		want      string
		wantUsage bool
	}{
		{"root help", []string{"--help"}, "Services and deployments\n", false},
		{"resource help", []string{"help", "services"}, "Create services, deploy changes, and read build logs", false},
		{"action help", []string{"help", "services", "list"}, "--per-page integer", false},
		{"completion", []string{"__complete", "services", "li"}, "list\tList services", false},
		{"version", []string{"--version"}, "test-version\n", false},
		{"request", []string{"services", "list", "--per-page", "5", "--skip-total=false", "--format", "json"}, `{"items":[]}`, false},
		{"unknown command", []string{"services", "lits"}, "", true},
		{"missing ID", []string{"services", "get"}, "", true},
		{"invalid number", []string{"services", "list", "--per-page", "five"}, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			command, err := NewTerminalCommand("test-version", server.URL, "test-key")
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			command.SetArgs(test.args)
			command.SetOut(&output)
			command.SetErr(io.Discard)
			err = command.Execute()
			if test.wantUsage {
				if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "--help") || output.Len() != 0 {
					t.Fatalf("expected a usage error with a help hint, got %v and output %q", err, &output)
				}
				return
			}
			if err != nil || !strings.Contains(output.String(), test.want) {
				t.Fatalf("expected %q in output, got %q and error %v", test.want, &output, err)
			}
		})
	}
}
