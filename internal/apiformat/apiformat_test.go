package apiformat

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestNegotiate(t *testing.T) {
	for accept, want := range map[string]Format{
		"":                                    JSON,
		"*/*":                                 JSON,
		"application/yaml":                    YAML,
		"text/toon":                           TOON,
		"text/toon; charset=utf-8":            TOON,
		"application/json, text/toon;q=0.5":   JSON,
		"application/json;q=0.4, text/toon":   TOON,
		"text/html, application/x-yaml;q=0.9": YAML,
		"image/png":                           JSON,
		"application/yaml;q=0, */*;q=0.1":     JSON,
		"application/problem+json":            JSON,
	} {
		if got := Negotiate(accept); got != want {
			t.Errorf("Negotiate(%q) = %s, want %s", accept, got, want)
		}
	}
}

const sample = `{"page":1,"items":[{"id":"svc1","name":"hello","port":3000,"credits":9007199254740991,"created":"2026-11-30 10:00:00.000Z","enabled":true,"ref":"null","version":"1.0","tags":["a","b"]},{"id":"svc2","name":"world","port":8080,"credits":0,"created":"2026-11-30 11:00:00.000Z","enabled":false,"ref":"main","version":"2","tags":[]}],"note":null}`

func TestEncodeKeepsOrderAndValues(t *testing.T) {
	for _, f := range []Format{YAML, TOON} {
		out, err := Encode([]byte(sample), f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		text := string(out)
		if strings.Index(text, "page") > strings.Index(text, "items") || !strings.Contains(text, "9007199254740991") {
			t.Fatalf("%s lost order or a large number:\n%s", f, text)
		}
		back, err := Decode(out, f)
		if err != nil {
			t.Fatalf("%s: decoding its own output: %v\n%s", f, err, text)
		}
		if !sameJSON(t, back, []byte(sample)) {
			t.Fatalf("%s round trip changed the document:\n%s\n%s", f, text, back)
		}
	}
}

func TestYAMLToJSONKeepsOrder(t *testing.T) {
	out, err := YAMLToJSON([]byte("b: 1\na:\n  - x\n  - 2.5\nc: 'true'\n"))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"b":1,"a":["x",2.5],"c":"true"}` {
		t.Fatalf("got %s", out)
	}
	if _, err := YAMLToJSON([]byte("a: 1\na: 2\n")); err == nil {
		t.Fatal("expected a duplicate key error")
	}
}

func TestDecodeRejectsInvalid(t *testing.T) {
	for f, body := range map[Format]string{JSON: "{", YAML: "a: [", TOON: "items[2]: a"} {
		if _, err := Decode([]byte(body), f); err == nil {
			t.Errorf("%s: expected an error for %q", f, body)
		}
	}
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	da, db := json.NewDecoder(strings.NewReader(string(a))), json.NewDecoder(strings.NewReader(string(b)))
	da.UseNumber()
	db.UseNumber()
	if da.Decode(&x) != nil || db.Decode(&y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}
