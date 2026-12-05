package platform

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func TestResolveFindsRecordsByName(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	token := userToken(t, app, "erin")
	ns := svc.GetString("namespace")
	base := "/api/namespaces/" + ns + "/resolve?"
	resolve := func(query string, status int) map[string]any {
		t.Helper()
		var out map[string]any
		raw := activityCall(t, app, token, "GET", base+query, "", status)
		if status == 200 {
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	for _, ref := range []string{"hello", svc.Id} {
		if got := resolve("kind=service&ref="+ref, 200); got["id"] != svc.Id || got["name"] != "hello" {
			t.Fatalf("service %s: %v", ref, got)
		}
	}
	version := rel.GetInt("version")
	for _, ref := range []string{"latest", "v" + itoa(version), itoa(version), rel.Id} {
		if got := resolve("kind=release&service=hello&ref="+ref, 200); got["id"] != rel.Id || got["service"] != svc.Id {
			t.Fatalf("release %s: %v", ref, got)
		}
	}
	if got := resolve("kind=member&ref=erin", 200); got["role"] == "" || got["user"] == "" {
		t.Fatalf("member: %v", got)
	}
	secret := mustCreate(t, app, "secrets", map[string]any{"namespace": ns, "name": "Deploy-Key", "kind": "git_https", "username": "u", "password": "x"})
	if got := resolve("kind=secret&ref=deploy-key", 200); got["id"] != secret.Id {
		t.Fatalf("secret ignoring case: %v", got)
	}
	resolve("kind=service&ref=missing", 404)
	resolve("kind=release&ref=latest", 400)
	resolve("kind=nothing&ref=x", 400)

	// Another namespace's records don't resolve.
	_, _ = newUser(t, app, "resolve-stranger")
	stranger := userToken(t, app, "resolve-stranger")
	activityCall(t, app, stranger, "GET", base+"kind=service&ref=hello", "", 404)
}

func TestPatchEnvChangesOnlyNamedVariables(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	token := userToken(t, app, "erin")
	path := "/api/services/" + svc.Id + "/env"
	activityCall(t, app, token, "PUT", path, `{"vars":[{"key":"KEEP","value":"1"},{"key":"DROP","value":"2"},{"key":"TOKEN","value":"s","secret":true}]}`, 200)
	activityCall(t, app, token, "PATCH", path, `{"set":[{"key":"NEW","value":"3"},{"key":"TOKEN","value":"t"}],"unset":["DROP"]}`, 200)
	var got struct {
		Vars []struct {
			Key, Value string
			Secret     bool
		}
	}
	if err := json.Unmarshal(activityCall(t, app, token, "GET", path, "", 200), &got); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, v := range got.Vars {
		keys = append(keys, v.Key)
		switch v.Key {
		case "KEEP":
			if v.Value != "1" {
				t.Fatalf("KEEP changed: %+v", v)
			}
		case "TOKEN":
			if !v.Secret {
				t.Fatal("TOKEN stopped being secret")
			}
		}
	}
	if strings.Join(keys, ",") != "KEEP,NEW,TOKEN" {
		t.Fatalf("variables after patch: %v", keys)
	}
	activityCall(t, app, token, "PATCH", path, `{"unset":["MISSING"]}`, 400)
	activityCall(t, app, token, "PATCH", path, `{}`, 400)
}

func itoa(n int) string { return strconv.Itoa(n) }

// Any runtime can require a mount path, such as workerd's .wrangler state, not only an
// application. A volume for its services must use that path.
func TestCodeRuntimeRequiresMountPath(t *testing.T) {
	app := newApp(t)
	svc, _, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	ns.Set("credits", 1000)
	if err := app.UnsafeWithoutHooks().Save(ns); err != nil {
		t.Fatal(err)
	}
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	rt.Set("required_mount_path", "/srv/.wrangler/")
	if err := app.Save(rt); err != nil {
		t.Fatalf("a code runtime couldn't require a mount path: %v", err)
	}
	if rt.GetString("required_mount_path") != ".wrangler" {
		t.Fatalf("mount path not cleaned: %q", rt.GetString("required_mount_path"))
	}
	if got := requiredMountPath(app, svc); got != ".wrangler" {
		t.Fatalf("requiredMountPath = %q", got)
	}
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	_, err = create(t, app, "volumes", map[string]any{"namespace": svc.GetString("namespace"), "name": "state", "pool": tierPool(app, tier), "runner": runner.Id, "size_mb": 64, "service": svc.Id, "mount_path": "data"})
	if err == nil || !strings.Contains(err.Error(), "/srv/.wrangler") {
		t.Fatalf("a volume at another path was accepted: %v", err)
	}
}
