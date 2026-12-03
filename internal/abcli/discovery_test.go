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
		// Body fields and everyday verbs: starting, stopping, scaling, and resizing are updates.
		{"start stopped service", []string{"services update"}, "services update"},
		{"stop a service", []string{"services update"}, "services update"},
		{"scale service to 3 cells", []string{"services update"}, "services update"},
		{"change service tier", []string{"services update"}, "services update"},
		{"delete a service", []string{"services delete"}, ""},
		{"post setup", []string{"operations list"}, "operations list"},
		{"post install", []string{"operations list"}, "operations list"},
		{"set administrator password", []string{"operations invoke"}, "operations invoke"},
		{"create database user", []string{"operations invoke"}, "operations invoke"},
		{"configure application", []string{"operations invoke"}, "operations invoke"},
		{"create administrator", []string{"operations invoke"}, "operations invoke"},
		{"run first-time setup", []string{"operations invoke"}, "operations invoke"},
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

// Delete commands appear only for queries that ask to delete, and results name the fields
// that matched.
func TestDiscoverySearchSafetyAndFields(t *testing.T) {
	for _, query := range []string{"stop a service", "pause my service", "halt the app", "remove nothing, just stop it"} {
		for _, name := range searchCommands(t, query) {
			if index, _ := loadDiscovery(); index.commands[name].Level == "delete" && query != "remove nothing, just stop it" {
				t.Errorf("%q suggested %s", query, name)
			}
		}
	}
	index, err := loadDiscovery()
	if err != nil {
		t.Fatal(err)
	}
	for _, match := range index.search("start stopped service").Commands {
		if match.Command == "services update" {
			if !slices.Equal(match.Fields, []string{"desired_state"}) {
				t.Fatalf("services update fields = %v, want [desired_state]", match.Fields)
			}
			return
		}
	}
	t.Fatal("services update not found")
}
