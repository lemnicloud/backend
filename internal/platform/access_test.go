package platform

import (
	"bufio"
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"angelcloud/backend/api"
)

// Routes are registered only through apiRoutes, so each one declares its access.
func TestRoutesAreRegisteredWithAccess(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	direct := regexp.MustCompile(`\bRouter\.(GET|POST|PUT|PATCH|DELETE|HEAD|SEARCH|Any|Route|Group)\(`)
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || file == "access.go" {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if direct.MatchString(line) {
				t.Errorf("%s:%d registers a route without an access declaration; use newRoutes", file, i+1)
			}
		}
	}
}

// Every collection is either declared for API keys or closed to them.
func TestCollectionsDeclareKeyAccess(t *testing.T) {
	app := newApp(t)
	collections, err := app.FindAllCollections()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range collections {
		_, declared := collectionPolicies[c.Name]
		closed := slices.Contains(keyClosedCollections, c.Name)
		if declared == closed {
			t.Errorf("collection %s must be in exactly one of collectionPolicies and keyClosedCollections", c.Name)
		}
	}
	for _, name := range append(slices.Collect(maps.Keys(collectionPolicies)), keyClosedCollections...) {
		if _, err := app.FindCollectionByNameOrId(name); err != nil {
			t.Errorf("a key access list names a missing collection %s", name)
		}
	}
}

var pathParam = regexp.MustCompile(`\{[a-z_]+\}`)

// A key below a route's level is refused before the handler runs, and routes that don't
// accept keys refuse every key.
func TestRouteLevelsRefuseLowerKeys(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	session := userToken(t, app, "erin")
	keys := map[string]createdAPIKey{}
	for _, level := range accessLevels {
		keys[level] = issueKey(t, app, session, svc.GetString("namespace"), level)
	}
	patterns := routePatterns()
	if len(patterns) < 60 {
		t.Fatalf("only %d routes registered", len(patterns))
	}
	for _, pattern := range patterns {
		a, _ := routePolicy(pattern)
		method, path, _ := strings.Cut(pattern, " ")
		path = pathParam.ReplaceAllString(path, "abcdefghijklmno")
		switch a.kind {
		case accessKeyed:
			for _, level := range accessLevels {
				if !levelCovers(level, a.level) {
					activityCall(t, app, keys[level].Token, method, path, "{}", 403)
				}
			}
		case accessUserOnly, accessPublic:
			activityCall(t, app, keys[levelDelete].Token, method, path, "{}", 403)
		default:
			t.Errorf("%s has no access declaration", pattern)
		}
	}
}

// The API reference documents each key-accessible operation at its declared level.
func TestAPIReferenceMatchesRouteLevels(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	activityCall(t, app, userToken(t, app, "erin"), "GET", "/api/namespaces/"+svc.GetString("namespace")+"/usage", "", 200)

	documented := map[string]string{}
	cliNames := map[string]string{}
	path, method := "", ""
	scanner := bufio.NewScanner(bytes.NewReader(api.OpenAPI))
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "  /") && strings.HasSuffix(line, ":"):
			path, method = strings.TrimSuffix(strings.TrimSpace(line), ":"), ""
		case path != "" && len(line) > 4 && line[:4] == "    " && line[4] != ' ' && strings.HasSuffix(line, ":"):
			method = strings.ToUpper(strings.TrimSuffix(strings.TrimSpace(line), ":"))
		case strings.HasPrefix(line, "components:"):
			path = ""
		case path != "" && method != "" && strings.Contains(line, "x-access-level:"):
			documented[method+" "+path] = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
		case path != "" && method != "" && strings.Contains(line, "x-cli:"):
			cliNames[method+" "+path] = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if len(documented) == 0 {
		t.Fatal("the API reference documents no x-access-level values")
	}
	recordOp := regexp.MustCompile(`^(GET|POST|PATCH|DELETE) /api/collections/([a-z_]+)/records(/\{id\})?$`)
	for op, level := range documented {
		if m := recordOp.FindStringSubmatch(op); m != nil {
			policy, ok := collectionPolicies[m[2]]
			want, allowed := levelRead, ok && policy.read
			switch {
			case m[1] == "POST":
				want, allowed = levelWrite, ok && policy.create != nil
			case m[1] == "PATCH":
				want, allowed = levelWrite, ok && policy.update != nil
			case m[1] == "DELETE":
				want, allowed = levelDelete, ok && policy.delete
			}
			if !allowed || level != want {
				t.Errorf("%s is documented at %s; the collection declaration allows %v at %s", op, level, allowed, want)
			}
			continue
		}
		a, ok := routePolicy(op)
		if !ok || a.kind != accessKeyed {
			t.Errorf("%s is documented for API keys but does not accept them", op)
			continue
		}
		if a.level != level {
			t.Errorf("%s is documented at %s but declared at %s", op, level, a.level)
		}
	}
	for _, pattern := range routePatterns() {
		if a, _ := routePolicy(pattern); a.kind == accessKeyed {
			if _, ok := documented[pattern]; !ok {
				t.Errorf("%s accepts API keys but is missing from the API reference", pattern)
			}
		}
	}
	checkCLINames(t, documented, cliNames)
}

// Every documented resource operation is an abcli command: "<resource> <action>" in kebab case,
// unique, and record operations use the collection's name with the standard verbs.
func checkCLINames(t *testing.T, documented, cliNames map[string]string) {
	t.Helper()
	kebab := regexp.MustCompile(`^[a-z]+(-[a-z]+)* [a-z]+(-[a-z]+)*$`)
	recordOp := regexp.MustCompile(`^(GET|POST|PATCH|DELETE) /api/collections/([a-z_]+)/records(/\{id\})?$`)
	seen := map[string]string{}
	for op := range documented {
		// MCP is a transport for these commands and cannot invoke itself.
		if op == "GET "+mcpPath || op == "POST "+mcpPath {
			if _, ok := cliNames[op]; ok {
				t.Errorf("%s must not declare a CLI command", op)
			}
			continue
		}
		name, ok := cliNames[op]
		if !ok {
			t.Errorf("%s has no x-cli command name", op)
			continue
		}
		if !kebab.MatchString(name) {
			t.Errorf("%s: x-cli %q must be \"<resource> <action>\" in kebab case", op, name)
		}
		if other, dup := seen[name]; dup {
			t.Errorf("x-cli %q names both %s and %s", name, other, op)
		}
		seen[name] = op
		if m := recordOp.FindStringSubmatch(op); m != nil {
			verb := map[string]string{"GET": "list", "POST": "create", "PATCH": "update", "DELETE": "delete"}[m[1]]
			if m[1] == "GET" && m[3] != "" {
				verb = "get"
			}
			if want := strings.ReplaceAll(m[2], "_", "-") + " " + verb; name != want {
				t.Errorf("%s: x-cli %q, want %q", op, name, want)
			}
		}
	}
	for op := range cliNames {
		if _, ok := documented[op]; !ok {
			t.Errorf("%s has an x-cli name but no x-access-level", op)
		}
	}
}

// The API reference's x-display names real fields, and its expansions are the ones the
// server allows API keys, labeled the same way.
func TestAPIReferenceDisplays(t *testing.T) {
	app := newApp(t)
	raw, err := api.OpenAPIJSON()
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]json.RawMessage
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	recordPath := regexp.MustCompile(`^/api/collections/([a-z_]+)/records(/\{id\})?$`)
	checked := 0
	for path, item := range spec.Paths {
		for method, rawOp := range item {
			var op struct {
				Display *struct {
					Columns []string
					Expand  map[string]string
				} `json:"x-display"`
			}
			if json.Unmarshal(rawOp, &op) != nil || op.Display == nil {
				continue
			}
			checked++
			m := recordPath.FindStringSubmatch(path)
			if m == nil {
				if len(op.Display.Expand) != 0 {
					t.Errorf("%s %s: only records API operations can expand relations", method, path)
				}
				continue
			}
			collection, err := app.FindCollectionByNameOrId(m[1])
			if err != nil {
				t.Fatal(err)
			}
			for _, column := range op.Display.Columns {
				if collection.Fields.GetByName(column) == nil {
					t.Errorf("%s %s: column %s is not a %s field", method, path, column, m[1])
				}
			}
			allowed := collectionPolicies[m[1]].expand
			for relation, label := range op.Display.Expand {
				if allowed[relation] != label {
					t.Errorf("%s %s: expands %s by %s; the server allows %q", method, path, relation, label, allowed[relation])
				}
			}
		}
	}
	if checked < 10 {
		t.Fatalf("only %d operations declare x-display", checked)
	}
}
