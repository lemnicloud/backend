package platform

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"google.golang.org/protobuf/proto"
)

const (
	shaA = "1111111111111111111111111111111111111111"
	shaB = "2222222222222222222222222222222222222222"
	shaC = "3333333333333333333333333333333333333333"
)

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestWebhookAuthorized(t *testing.T) {
	const secret = "s3cret"
	// Odd spacing and escapes: the signature covers these exact bytes, not a re-encoding.
	raw := []byte("{ \"ref\" : \"refs/heads/main\",\n\"msg\":\"caf\\u00e9\" }")
	reencoded, _ := json.Marshal(map[string]string{"ref": "refs/heads/main", "msg": "café"})
	h := func(kv ...string) http.Header {
		out := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			out.Set(kv[i], kv[i+1])
		}
		return out
	}
	cases := []struct {
		name, kind string
		header     http.Header
		body       []byte
		want       bool
	}{
		{"github signed", webhookGitHub, h("X-Hub-Signature-256", sign(secret, raw)), raw, true},
		{"github re-encoded body", webhookGitHub, h("X-Hub-Signature-256", sign(secret, raw)), reencoded, false},
		{"github no prefix", webhookGitHub, h("X-Hub-Signature-256", strings.TrimPrefix(sign(secret, raw), "sha256=")), raw, false},
		{"github sha1 prefix", webhookGitHub, h("X-Hub-Signature-256", "sha1="+strings.TrimPrefix(sign(secret, raw), "sha256=")), raw, false},
		{"github wrong secret", webhookGitHub, h("X-Hub-Signature-256", sign("other", raw)), raw, false},
		{"github not hex", webhookGitHub, h("X-Hub-Signature-256", "sha256=zz"), raw, false},
		{"github missing", webhookGitHub, h(), raw, false},
		{"gitea hub signature, junk gitea signature", webhookGitea, h("X-Hub-Signature-256", sign(secret, raw), "X-Gitea-Signature", "junk"), raw, true},
		{"gitea only its own signature", webhookGitea, h("X-Gitea-Signature", strings.TrimPrefix(sign(secret, raw), "sha256=")), raw, false},
		{"gitlab token", webhookGitLab, h("X-Gitlab-Token", secret), raw, true},
		{"gitlab wrong token", webhookGitLab, h("X-Gitlab-Token", secret+"x"), raw, false},
		{"gitlab signature instead", webhookGitLab, h("X-Hub-Signature-256", sign(secret, raw)), raw, false},
		{"generic bearer", webhookGeneric, h("Authorization", "Bearer "+secret), nil, true},
		{"generic without bearer", webhookGeneric, h("Authorization", secret), nil, false},
		{"generic empty bearer", webhookGeneric, h("Authorization", "Bearer "), nil, false},
		{"unknown kind", "svn", h("Authorization", "Bearer "+secret), nil, false},
	}
	for _, c := range cases {
		if got := webhookAuthorized(c.kind, c.header, c.body, secret); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

func TestReadWebhookPush(t *testing.T) {
	push := func(ref, after string) string {
		return `{"ref":"` + ref + `","after":"` + after + `"}`
	}
	form := "payload=" + url.QueryEscape(push("refs/heads/main", shaA))
	cases := []struct {
		name, kind string
		header     map[string]string
		body       string
		commit     string
		ignored    string
		ping, bad  bool
	}{
		{name: "github push", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "push"}, body: push("refs/heads/main", shaA), commit: shaA},
		{name: "github form", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "push", "Content-Type": "application/x-www-form-urlencoded"}, body: form, commit: shaA},
		{name: "github sha-256", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "push"}, body: push("refs/heads/main", strings.Repeat("ab", 32)), commit: strings.Repeat("ab", 32)},
		{name: "github ping", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "ping"}, body: `{}`, ping: true},
		{name: "github issues", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "issues"}, body: `{}`, ignored: "Not a push event."},
		{name: "github tag", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "push"}, body: push("refs/tags/v1", shaA), ignored: "Not a branch push."},
		{name: "github other branch", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "push"}, body: push("refs/heads/dev", shaA), ignored: "Not the service's branch."},
		{name: "github deleted", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "push"}, body: `{"ref":"refs/heads/main","after":"` + shaA + `","deleted":true}`, ignored: "The branch was deleted."},
		{name: "github zero sha", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "push"}, body: push("refs/heads/main", strings.Repeat("0", 40)), ignored: "The branch was deleted."},
		{name: "github short sha", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "push"}, body: push("refs/heads/main", "abc123"), bad: true},
		{name: "github upper-case sha", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "push"}, body: push("refs/heads/main", strings.ToUpper(strings.Repeat("ab", 20))), bad: true},
		{name: "github not json", kind: webhookGitHub, header: map[string]string{"X-GitHub-Event": "push"}, body: `nope`, bad: true},
		{name: "gitlab checkout_sha", kind: webhookGitLab, header: map[string]string{"X-Gitlab-Event": "Push Hook"}, body: `{"object_kind":"push","ref":"refs/heads/main","before":"` + shaA + `","after":"` + shaB + `","checkout_sha":"` + shaC + `"}`, commit: shaC},
		{name: "gitlab delete", kind: webhookGitLab, header: map[string]string{"X-Gitlab-Event": "Push Hook"}, body: `{"object_kind":"push","ref":"refs/heads/main","after":"` + strings.Repeat("0", 40) + `","checkout_sha":null}`, ignored: "The branch was deleted."},
		{name: "gitlab tag push", kind: webhookGitLab, header: map[string]string{"X-Gitlab-Event": "Tag Push Hook"}, body: push("refs/tags/v1", shaA), ignored: "Not a push event."},
		{name: "gitlab merge request", kind: webhookGitLab, header: map[string]string{"X-Gitlab-Event": "System Hook"}, body: `{"object_kind":"merge_request"}`, ignored: "Not a push event."},
		{name: "gitea push", kind: webhookGitea, header: map[string]string{"X-Gitea-Event": "push"}, body: push("refs/heads/main", shaA), commit: shaA},
		{name: "forgejo push", kind: webhookGitea, header: map[string]string{"X-Forgejo-Event": "push"}, body: push("refs/heads/main", shaA), commit: shaA},
		{name: "gitea create", kind: webhookGitea, header: map[string]string{"X-Gitea-Event": "create"}, body: `{}`, ignored: "Not a push event."},
		{name: "fork without an event header", kind: webhookGitea, body: push("refs/heads/main", shaA), commit: shaA},
		{name: "fork without an event header, not a push", kind: webhookGitea, body: `{"action":"opened"}`, ignored: "Not a push event."},
		{name: "generic ignores the body", kind: webhookGeneric, body: push("refs/heads/dev", shaA)},
	}
	for _, c := range cases {
		h := http.Header{}
		for k, v := range c.header {
			h.Set(k, v)
		}
		got, err := readWebhookPush(c.kind, h, []byte(c.body), "main")
		if c.bad {
			if err == nil {
				t.Errorf("%s: accepted", c.name)
			}
			continue
		}
		if err != nil || got.commit != c.commit || got.ignored != c.ignored || got.ping != c.ping {
			t.Errorf("%s: got %+v, %v", c.name, got, err)
		}
	}
}

// webhookFixture is a deployable service and the Platform serving it, with a fake clock for rate limits.
type webhookFixture struct {
	app    *tests.TestApp
	p      *Platform
	svc    *core.Record
	runner *core.Record
	now    time.Time
	mux    http.Handler
}

func newWebhookFixture(t *testing.T) *webhookFixture {
	t.Helper()
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	f := &webhookFixture{app: app, p: Register(app), now: time.Now()}
	f.p.webhookLimits.now = func() time.Time { return f.now }
	f.p.webhookFailures.now = func() time.Time { return f.now }
	svc, current, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	v, _ := app.FindRecordById("runtime_versions", current.GetString("runtime_version"))
	v.Set("status", "ready")
	if err := app.Save(v); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("ref", "main")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	f.svc, f.runner = svc, runner
	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	se := &core.ServeEvent{App: app, Router: router}
	if err := app.OnServe().Trigger(se, func(e *core.ServeEvent) error {
		f.mux, err = e.Router.BuildMux()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// call makes a request and returns its status, body and headers.
func (f *webhookFixture) call(t *testing.T, method, url string, headers map[string]string, body string) (int, map[string]any, http.Header) {
	t.Helper()
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Header()
}

// list makes a GET that returns an array.
func (f *webhookFixture) list(t *testing.T, url string, headers map[string]string) (int, []map[string]any) {
	t.Helper()
	req := httptest.NewRequest("GET", url, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	var out []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (f *webhookFixture) createHook(t *testing.T, kind string) (id, secret string) {
	t.Helper()
	status, out, _ := f.call(t, "POST", "/api/services/"+f.svc.Id+"/webhooks", map[string]string{"Authorization": userToken(t, f.app, "erin")}, `{"kind":"`+kind+`"}`)
	if status != 200 || out["secret"] == nil {
		t.Fatalf("creating a %s webhook: %d %v", kind, status, out)
	}
	return out["id"].(string), out["secret"].(string)
}

func (f *webhookFixture) push(t *testing.T, id, secret, delivery, commit string) (int, map[string]any) {
	t.Helper()
	body := `{"ref":"refs/heads/main","before":"` + strings.Repeat("0", 40) + `","after":"` + commit + `"}`
	status, out, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{
		"X-GitHub-Event": "push", "X-GitHub-Delivery": delivery, "Content-Type": "application/json",
		"X-Hub-Signature-256": sign(secret, []byte(body)),
	}, body)
	return status, out
}

func (f *webhookFixture) release(t *testing.T, deployment string) *core.Record {
	t.Helper()
	dep, err := f.app.FindRecordById("deployments", deployment)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := f.app.FindRecordById("releases", dep.GetString("release"))
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func TestWebhookDeploysThePushedCommit(t *testing.T) {
	f := newWebhookFixture(t)
	id, secret := f.createHook(t, webhookGitHub)
	if got := plainField(t, f.app, "webhooks", id, "secret"); got != secret || len(secret) != 64 {
		t.Fatalf("sealed secret %q, want %q", got, secret)
	}
	if raw, _ := f.app.FindRecordById("webhooks", id); raw.GetString("secret_sealed") == "" || strings.Contains(raw.GetString("secret_sealed"), secret) {
		t.Fatal("the secret isn't sealed")
	}

	status, out := f.push(t, id, secret, "d1", shaA)
	if status != 202 || out["commit"] != shaA {
		t.Fatalf("push: %d %v", status, out)
	}
	dep, _ := f.app.FindRecordById("deployments", out["deployment"].(string))
	rel := f.release(t, dep.Id)
	if rel.GetString("ref") != shaA || !rel.GetBool("pinned") || dep.GetString("webhook") != id || dep.GetString("created_by") != "" {
		t.Fatalf("release %v, deployment %v", rel.FieldsData(), dep.FieldsData())
	}
	if !strings.Contains(dep.GetString("events"), "Deploying 111111111111 from a push to main") {
		t.Errorf("events %s", dep.GetString("events"))
	}
	snap, err := snapshot(f.app, f.runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	var sent *api.Release
	for i := range snap.Releases {
		if snap.Releases[i].ID == rel.Id {
			sent = &snap.Releases[i]
		}
	}
	if sent == nil || sent.Commit != shaA || sent.Ref != shaA {
		t.Fatalf("runner release %+v", sent)
	}

	// The runner receives protobuf, not the internal snapshot. Pinning must
	// survive that handoff so an uncached push is fetched by its exact SHA.
	wire, err := releaseProto(*sent)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := proto.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	var received runnerv1.Release
	if err := proto.Unmarshal(encoded, &received); err != nil {
		t.Fatal(err)
	}
	if received.GetCommit() != shaA || received.GetRef() != shaA {
		t.Fatalf("protobuf lost the pushed commit: %+v", &received)
	}

	// The same delivery again, and the same commit in a new one, deploy nothing.
	if status, out := f.push(t, id, secret, "d1", shaA); status != 200 || out["ignored"] != "Duplicate delivery." {
		t.Fatalf("duplicate: %d %v", status, out)
	}
	if status, out := f.push(t, id, secret, "d1b", shaA); status != 200 || out["ignored"] != "This commit is already deployed." {
		t.Fatalf("same commit: %d %v", status, out)
	}

	// A second push. Its runner checks out the wrong commit, so its deploy fails.
	status, out = f.push(t, id, secret, "d2", shaB)
	if status != 202 {
		t.Fatalf("second push: %d %v", status, out)
	}
	relB := f.release(t, out["deployment"].(string))
	if err := applyReleaseStatus(context.Background(), f.app, relB, api.ReleaseStatus{Status: "ready", CommitSHA: shaC}); err != nil {
		t.Fatal(err)
	}
	relB, _ = f.app.FindRecordById("releases", relB.Id)
	if relB.GetString("status") != "failed" || !strings.Contains(relB.GetString("error"), "doesn't match") {
		t.Fatalf("mismatched commit: %v", relB.FieldsData())
	}
	if svc, _ := f.app.FindRecordById("services", f.svc.Id); svc.GetString("release") == relB.Id {
		t.Fatal("the service took a release with the wrong commit")
	}

	f.now = f.now.Add(time.Hour) // past the per-webhook burst
	// Replaying the older delivery would roll back: ignored. Redelivering the failed latest one deploys again.
	if status, out := f.push(t, id, secret, "d1", shaA); status != 200 || out["ignored"] != "Duplicate delivery." {
		t.Fatalf("replay: %d %v", status, out)
	}
	if status, out := f.push(t, id, secret, "d2", shaB); status != 202 {
		t.Fatalf("redelivery: %d %v", status, out)
	}
	if n, _ := f.app.CountRecords("webhook_deliveries", dbx.HashExp{"webhook": id, "delivery_id": "d2"}); n != 1 {
		t.Fatalf("d2 recorded %d times", n)
	}

	f.now = f.now.Add(time.Hour)
	// No capacity: rejected with 503 and recorded. Once there is, the redelivery deploys.
	f.runner.Set("last_heartbeat", types.NowDateTime().Add(-time.Hour))
	if err := f.app.Save(f.runner); err != nil {
		t.Fatal(err)
	}
	if status, out := f.push(t, id, secret, "d3", shaC); status != 503 {
		t.Fatalf("no runner: %d %v", status, out)
	}
	d3, _ := f.app.FindFirstRecordByFilter("webhook_deliveries", "delivery_id = 'd3'")
	if d3 == nil || d3.GetString("outcome") != "rejected" {
		t.Fatalf("d3 %v", d3)
	}
	f.runner.Set("last_heartbeat", types.NowDateTime())
	if err := f.app.Save(f.runner); err != nil {
		t.Fatal(err)
	}
	if status, out := f.push(t, id, secret, "d3", shaC); status != 202 {
		t.Fatalf("redelivery after capacity: %d %v", status, out)
	}

	// Pushes elsewhere are acknowledged and deploy nothing.
	ping := []byte(`{"zen":"hi"}`)
	if status, _, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"X-GitHub-Event": "ping", "X-Hub-Signature-256": sign(secret, ping)}, string(ping)); status != 200 {
		t.Fatalf("ping: %d", status)
	}
	f.now = f.now.Add(time.Hour)
	other := `{"ref":"refs/heads/dev","after":"` + shaA + `"}`
	if status, out, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"X-GitHub-Event": "push", "X-GitHub-Delivery": "d4", "X-Hub-Signature-256": sign(secret, []byte(other))}, other); status != 200 || out["ignored"] != "Not the service's branch." {
		t.Fatalf("other branch: %d %v", status, out)
	}
	if status, _, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": sign(secret, []byte(`nope`))}, `nope`); status != 400 {
		t.Fatalf("malformed: %d", status)
	}

	status, list := f.list(t, "/api/services/"+f.svc.Id+"/webhooks", map[string]string{"Authorization": userToken(t, f.app, "erin")})
	if status != 200 || len(list) != 1 || list[0]["secret"] != nil || !strings.HasSuffix(list[0]["url"].(string), "/api/webhooks/"+id) {
		t.Fatalf("list: %d %v", status, list)
	}
}

func TestWebhookResponses(t *testing.T) {
	f := newWebhookFixture(t)
	id, secret := f.createHook(t, webhookGeneric)
	erin := map[string]string{"Authorization": userToken(t, f.app, "erin")}

	status, out, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"Authorization": "Bearer " + secret}, "")
	if status != 202 || out["commit"] != nil {
		t.Fatalf("generic: %d %v", status, out)
	}
	if rel := f.release(t, out["deployment"].(string)); rel.GetString("ref") != "main" || rel.GetBool("pinned") {
		t.Fatalf("generic release %v", rel.FieldsData())
	}
	if status, _, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"Authorization": secret}, ""); status != 401 {
		t.Fatalf("without Bearer: %d", status)
	}
	if status, _, _ := f.call(t, "POST", "/api/webhooks/"+id+"?secret="+secret, nil, ""); status != 401 {
		t.Fatalf("secret in the query: %d", status)
	}
	if status, _, _ := f.call(t, "POST", "/api/webhooks/aaaaaaaaaaaaaaa", map[string]string{"Authorization": "Bearer " + secret}, ""); status != 404 {
		t.Fatalf("unknown webhook: %d", status)
	}
	if status, _, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"Authorization": "Bearer " + secret}, strings.Repeat("x", maxWebhookBody+1)); status != 413 {
		t.Fatalf("large body: %d", status)
	}

	// Per webhook: a burst of 5, then 429 until a token comes back.
	f.now = f.now.Add(time.Hour)
	for i := 0; i < 5; i++ {
		if status, _, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"Authorization": "Bearer " + secret}, ""); status != 202 {
			t.Fatalf("call %d: %d", i, status)
		}
	}
	status, _, header := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"Authorization": "Bearer " + secret}, "")
	if status != 429 || header.Get("Retry-After") != "12" {
		t.Fatalf("over the limit: %d, Retry-After %q", status, header.Get("Retry-After"))
	}
	f.now = f.now.Add(12 * time.Second)
	if status, _, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"Authorization": "Bearer " + secret}, ""); status != 202 {
		t.Fatalf("after waiting: %d", status)
	}

	// Rotating: the old secret stops working, and the new one is shown once.
	status, out, _ = f.call(t, "POST", "/api/services/"+f.svc.Id+"/webhooks/"+id+"/rotate", erin, "")
	if status != 200 || out["secret"] == nil || out["secret"] == secret {
		t.Fatalf("rotate: %d %v", status, out)
	}
	f.now = f.now.Add(time.Hour)
	if status, _, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"Authorization": "Bearer " + secret}, ""); status != 401 {
		t.Fatalf("old secret: %d", status)
	}
	if status, _, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"Authorization": "Bearer " + out["secret"].(string)}, ""); status != 202 {
		t.Fatalf("new secret: %d", status)
	}
	// Changing the kind keeps the secret, and doesn't show it.
	status, changed, _ := f.call(t, "PATCH", "/api/services/"+f.svc.Id+"/webhooks/"+id, erin, `{"kind":"gitlab","name":" Mirror "}`)
	if status != 200 || changed["secret"] != nil || changed["kind"] != "gitlab" || changed["id"] != id || changed["name"] != "Mirror" {
		t.Fatalf("change kind: %d %v", status, changed)
	}

	// Failed attempts from one address: 20, then 429 for everything from it.
	f.now = f.now.Add(time.Hour)
	for i := 0; i < 19; i++ {
		f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"X-Gitlab-Token": "wrong"}, "")
	}
	if status, _, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"X-Gitlab-Token": out["secret"].(string)}, ""); status == 429 {
		t.Fatal("limited before 20 failures")
	}
	f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"X-Gitlab-Token": "wrong"}, "")
	if status, _, _ := f.call(t, "POST", "/api/webhooks/"+id, map[string]string{"X-Gitlab-Token": out["secret"].(string)}, ""); status != 429 {
		t.Fatalf("after 20 failures: %d", status)
	}
	// The limit is per webhook: another tenant's webhook from the same address still works.
	other, otherSecret := f.createHook(t, webhookGitHub)
	if status, _ := f.push(t, other, otherSecret, "other-1", shaA); status == 429 {
		t.Fatal("one webhook's failures throttled another webhook")
	}
}

func TestWebhookConsoleAccess(t *testing.T) {
	f := newWebhookFixture(t)
	erin := map[string]string{"Authorization": userToken(t, f.app, "erin")}
	base := "/api/services/" + f.svc.Id + "/webhooks"
	if status, list := f.list(t, base, erin); status != 200 || len(list) != 0 {
		t.Fatalf("no webhooks yet: %d %v", status, list)
	}
	if status, _, _ := f.call(t, "POST", base, erin, `{"kind":"svn"}`); status != 400 {
		t.Fatalf("unknown kind: %d", status)
	}
	if status, _, _ := f.call(t, "POST", base, erin, `{}`); status != 400 {
		t.Fatalf("no kind: %d", status)
	}
	if status, _, _ := f.call(t, "POST", base, erin, `{"kind":"github","name":"`+strings.Repeat("n", 65)+`"}`); status != 400 {
		t.Fatalf("long name: %d", status)
	}
	id, _ := f.createHook(t, webhookGitea)

	reader, _ := newUser(t, f.app, "rita")
	ns, _ := f.app.FindRecordById("namespaces", f.svc.GetString("namespace"))
	ns.Set("readers", append(ns.GetStringSlice("readers"), reader.Id))
	if err := f.app.Save(ns); err != nil {
		t.Fatal(err)
	}
	rita := map[string]string{"Authorization": userToken(t, f.app, "rita")}
	if status, list := f.list(t, base, rita); status != 200 || len(list) != 1 {
		t.Fatalf("reader list: %d %v", status, list)
	}
	if status, _ := f.list(t, base+"/"+id+"/deliveries", rita); status != 200 {
		t.Fatalf("reader deliveries: %d", status)
	}
	for _, c := range []struct{ method, path string }{{"POST", ""}, {"PATCH", "/" + id}, {"POST", "/" + id + "/rotate"}, {"DELETE", "/" + id}} {
		if status, _, _ := f.call(t, c.method, base+c.path, rita, `{"kind":"github"}`); status != 404 {
			t.Errorf("reader %s %s: %d", c.method, c.path, status)
		}
	}
	newUser(t, f.app, "mallory")
	if status, _ := f.list(t, base, map[string]string{"Authorization": userToken(t, f.app, "mallory")}); status != 404 {
		t.Fatalf("outsider: %d", status)
	}
	if status, _, _ := f.call(t, "GET", "/api/collections/webhooks/records", erin, ""); status == 200 {
		t.Fatal("the records API lists webhooks")
	}

	// Another service's webhook isn't reachable through this service.
	other := mustCreate(t, f.app, "services", map[string]any{"namespace": f.svc.GetString("namespace"), "name": "other", "type": "web",
		"repo_url": "https://git.example.com/other.git", "runtime": f.svc.GetString("runtime"), "entrypoint": "./x", "tier": f.svc.GetString("tier"), "cell_count": 1})
	for _, c := range []struct{ method, path string }{{"PATCH", ""}, {"POST", "/rotate"}, {"DELETE", ""}, {"GET", "/deliveries"}} {
		if status, _, _ := f.call(t, c.method, "/api/services/"+other.Id+"/webhooks/"+id+c.path, erin, `{"kind":"github"}`); status != 404 {
			t.Errorf("through another service %s %s: %d", c.method, c.path, status)
		}
	}

	if status, _, _ := f.call(t, "DELETE", base+"/"+id, erin, ""); status != 204 {
		t.Fatalf("delete: %d", status)
	}
	if _, err := f.app.FindRecordById("webhooks", id); err == nil {
		t.Fatal("not deleted")
	}

	// A service deleted takes its webhooks with it.
	a, _ := f.createHook(t, webhookGitHub)
	b, _ := f.createHook(t, webhookGitLab)
	svc, _ := f.app.FindRecordById("services", f.svc.Id)
	if err := f.app.Delete(svc); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a, b} {
		if _, err := f.app.FindRecordById("webhooks", id); err == nil {
			t.Fatal("a webhook outlived its service")
		}
	}
}

// Several webhooks on one service each deploy, and a commit one of them already deployed isn't
// deployed again when another sends it, as when a repository is mirrored.
func TestSeveralWebhooks(t *testing.T) {
	f := newWebhookFixture(t)
	gh, ghSecret := f.createHook(t, webhookGitHub)
	mirror, mirrorSecret := f.createHook(t, webhookGitea)
	generic, genericSecret := f.createHook(t, webhookGeneric)
	if gh == mirror || mirror == generic {
		t.Fatal("ids repeat")
	}
	if status, list := f.list(t, "/api/services/"+f.svc.Id+"/webhooks", map[string]string{"Authorization": userToken(t, f.app, "erin")}); status != 200 || len(list) != 3 {
		t.Fatalf("list: %d %v", status, list)
	}
	if status, out := f.push(t, gh, ghSecret, "d1", shaA); status != 202 {
		t.Fatalf("github: %d %v", status, out)
	}
	// One webhook's secret doesn't open another.
	if status, _ := f.push(t, mirror, ghSecret, "d1", shaB); status != 401 {
		t.Fatalf("crossed secret: %d", status)
	}
	body := `{"ref":"refs/heads/main","after":"` + shaA + `"}`
	status, out, _ := f.call(t, "POST", "/api/webhooks/"+mirror, map[string]string{"X-Gitea-Event": "push", "X-Gitea-Delivery": "d1", "X-Hub-Signature-256": sign(mirrorSecret, []byte(body))}, body)
	if status != 200 || out["ignored"] != "This commit is already deployed." {
		t.Fatalf("mirror of the same commit: %d %v", status, out)
	}
	body = `{"ref":"refs/heads/main","after":"` + shaB + `"}`
	if status, out, _ := f.call(t, "POST", "/api/webhooks/"+mirror, map[string]string{"X-Gitea-Event": "push", "X-Gitea-Delivery": "d2", "X-Hub-Signature-256": sign(mirrorSecret, []byte(body))}, body); status != 202 {
		t.Fatalf("mirror of a new commit: %d %v", status, out)
	}
	if status, _, _ := f.call(t, "POST", "/api/webhooks/"+generic, map[string]string{"Authorization": "Bearer " + genericSecret}, ""); status != 202 {
		t.Fatalf("generic: %d", status)
	}
	// Each webhook keeps its own deliveries.
	erin := map[string]string{"Authorization": userToken(t, f.app, "erin")}
	for id, want := range map[string]int{gh: 1, mirror: 2, generic: 1} {
		if status, list := f.list(t, "/api/services/"+f.svc.Id+"/webhooks/"+id+"/deliveries", erin); status != 200 || len(list) != want {
			t.Errorf("deliveries of %s: %d, %d, want %d", id, status, len(list), want)
		}
	}
}

func TestWebhookNeedsAGitService(t *testing.T) {
	f := newWebhookFixture(t)
	svc, _ := f.app.FindRecordById("services", f.svc.Id)
	svc.Set("repo_url", "")
	svc.Set("source_filename", "server.js")
	svc.Set("source_code", "console.log(1)\n")
	if err := f.app.Save(svc); err != nil {
		t.Fatal(err)
	}
	status, out, _ := f.call(t, "POST", "/api/services/"+f.svc.Id+"/webhooks", map[string]string{"Authorization": userToken(t, f.app, "erin")}, `{"kind":"github"}`)
	if status != 400 || !strings.Contains(out["message"].(string), "Git repository") {
		t.Fatalf("editor service: %d %v", status, out)
	}
}

func TestPruneWebhookDeliveries(t *testing.T) {
	f := newWebhookFixture(t)
	id, _ := f.createHook(t, webhookGitHub)
	now := time.Now()
	for i := 0; i < keepWebhookDeliveries+5; i++ {
		created := now.Add(-time.Duration(i) * time.Minute)
		if i == 0 {
			created = now.Add(-webhookDeliveryLifetime - time.Hour) // too old, though newest by id
		}
		ts, _ := types.ParseDateTime(created.UTC())
		_, err := f.app.DB().Insert("webhook_deliveries", dbx.Params{
			"id": core.GenerateDefaultRandomId(), "webhook": id, "outcome": "ignored",
			"created": ts.String(), "updated": ts.String(),
		}).Execute()
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := pruneWebhookDeliveries(f.app, now); err != nil {
		t.Fatal(err)
	}
	if n, _ := f.app.CountRecords("webhook_deliveries", dbx.HashExp{"webhook": id}); n != keepWebhookDeliveries {
		t.Fatalf("kept %d", n)
	}
}

func TestWebhookPinSurvivesEnvAndUnmetEnvRejects(t *testing.T) {
	f := newWebhookFixture(t)
	id, secret := f.createHook(t, webhookGitHub)
	status, out := f.push(t, id, secret, "d1", shaA)
	if status != 202 {
		t.Fatalf("push: %d %v", status, out)
	}
	rel := f.release(t, out["deployment"].(string))
	if err := applyReleaseStatus(context.Background(), f.app, rel, api.ReleaseStatus{Status: "ready", CommitSHA: shaA}); err != nil {
		t.Fatal(err)
	}
	if svc, _ := f.app.FindRecordById("services", f.svc.Id); svc.GetString("release") != rel.Id {
		t.Fatal("the pinned release isn't current")
	}
	dep, err := envRelease(f.app, f.svc.Id, "", []string{"X"})
	if err != nil || dep == nil {
		t.Fatalf("env release: %v", err)
	}
	envRel := f.release(t, dep.Id)
	if envRel.GetString("ref") != shaA || !envRel.GetBool("pinned") || envRel.GetString("commit_sha") != shaA {
		t.Fatalf("env release %v", envRel.FieldsData())
	}

	// A required variable left unset: rejected, and recorded.
	svc, _ := f.app.FindRecordById("services", f.svc.Id)
	rt, _ := f.app.FindRecordById("runtimes", svc.GetString("runtime"))
	rt.Set("required_envs", map[string]any{"DATABASE_URL": map[string]any{"description": "Database"}})
	if err := f.app.Save(rt); err != nil {
		t.Fatal(err)
	}
	if status, out := f.push(t, id, secret, "d2", shaB); status != 422 || !strings.Contains(out["message"].(string), "DATABASE_URL") {
		t.Fatalf("unmet env: %d %v", status, out)
	}
}

// The hosted MCP server calls the API on loopback and forwards its caller's origin, so a
// webhook created through it shows the public URL, not http://127.0.0.1.
func TestPublicOriginFollowsForwardedHost(t *testing.T) {
	r := httptest.NewRequest("POST", "http://127.0.0.1:3000/api/services/x/webhooks", nil)
	if scheme, host := publicOrigin(r); scheme != "http" || host != "127.0.0.1:3000" {
		t.Fatalf("plain loopback: %s %s", scheme, host)
	}
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-Host", "angelbase.ai.id")
	if scheme, host := publicOrigin(r); scheme != "https" || host != "angelbase.ai.id" {
		t.Fatalf("forwarded: %s %s", scheme, host)
	}
}
