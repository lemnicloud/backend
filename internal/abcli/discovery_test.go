package abcli

import (
	"slices"
	"testing"
)

func searchCommands(t *testing.T, query string) []string {
	t.Helper()
	index, err := loadDiscovery()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, match := range index.search(query).Commands {
		names = append(names, match.Command)
	}
	return names
}

// A query that names a command's resource and action finds it, even among other words, and a
// query about several resources returns the best command of each.
func TestDiscoverySearchRanksNamedCommands(t *testing.T) {
	for _, test := range []struct {
		query string
		want  []string
		first string
	}{
		// From an agent that missed "services list" here.
		{"list all services across namespaces, pagination, list namespaces", []string{"services list", "namespaces list"}, ""},
		{"show deployment logs", []string{"services build-log"}, "services build-log"},
		{"deploy a service", []string{"services deploy"}, "services deploy"},
		{"read the source of a service", []string{"services source-read"}, "services source-read"},
	} {
		got := searchCommands(t, test.query)
		if len(got) > searchLimit {
			t.Errorf("%q returned %d commands", test.query, len(got))
		}
		for _, want := range test.want {
			if !slices.Contains(got, want) {
				t.Errorf("%q returned %v, missing %q", test.query, got, want)
			}
		}
		if test.first != "" && (len(got) == 0 || got[0] != test.first) {
			t.Errorf("%q returned %v, want %q first", test.query, got, test.first)
		}
	}
}
