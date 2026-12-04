package platform

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func TestSavedEditorSource(t *testing.T) {
	app := newApp(t)
	svc, release, _ := deployFixture(t, app, 0)
	token := userToken(t, app, "erin")
	readKey := issueKey(t, app, token, svc.GetString("namespace"), levelRead)
	writeKey := issueKey(t, app, token, svc.GetString("namespace"), levelWrite)
	stranger, err := newUser(t, app, "source-stranger")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := app.FindFirstRecordByData("namespaces", "personal_for", stranger.Id)
	if err != nil {
		t.Fatal(err)
	}
	foreignKey := issueKey(t, app, userToken(t, app, "source-stranger"), foreign.Id, levelWrite)
	const original = "header\r\n  private_canary  \r\nrepeat\nrepeat\naaa\ntail\n"
	srv := serveApp(t, app)
	path := "/api/services/" + svc.Id + "/source"
	call := func(method, path, key, body string, want int) []byte {
		t.Helper()
		res := jsonRequest(t, srv.URL, method, path, key, body)
		if res.status != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, res.status, want, res.body)
		}
		return res.body
	}
	call(http.MethodGet, path, readKey.Token, "", 404)
	svc, err = app.FindRecordById("services", svc.Id)
	if err != nil {
		t.Fatal(err)
	}
	svc.Set("repo_url", "")
	svc.Set("source_filename", "main.js")
	svc.Set("source_code", original)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	if err := setRelease(app, svc.Id, release); err != nil {
		t.Fatal(err)
	}
	decode := func(raw []byte) sourcePage {
		t.Helper()
		var page sourcePage
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	page := decode(call(http.MethodGet, path+"?start_line=2&limit=1", readKey.Token, "", 200))
	if page.Filename != "main.js" || page.Revision == "" || page.LineCount != 7 || page.NextLine != 3 ||
		len(page.Lines) != 1 || page.Lines[0] != (sourceLine{Number: 2, Text: "  private_canary  \r"}) {
		t.Fatalf("read page: %+v", page)
	}
	grep := decode(call(http.MethodPost, path+"/search", readKey.Token, `{"pattern":"^REPEAT$","ignore_case":true,"context":1,"limit":1}`, 200))
	if grep.Revision != page.Revision || grep.NextLine != 4 || len(grep.Lines) != 3 || !grep.Lines[1].Match || grep.Lines[1].Number != 3 {
		t.Fatalf("grep page: %+v", grep)
	}
	empty := decode(call(http.MethodPost, path+"/search", readKey.Token, `{"pattern":"zzzz"}`, 200))
	if empty.Lines == nil || len(empty.Lines) != 0 || empty.NextLine != 0 {
		t.Fatalf("empty search: %+v", empty)
	}
	if got := decode(call(http.MethodGet, path+"?limit=500", readKey.Token, "", 200)); got.Revision != page.Revision || got.LineCount != 7 {
		t.Fatalf("limit 500: %+v", got)
	}
	call(http.MethodGet, path+"?limit=501", readKey.Token, "", 400)
	call(http.MethodPost, path+"/search", readKey.Token, `{"pattern":"["}`, 400)
	call(http.MethodGet, path, foreignKey.Token, "", 404)
	call(http.MethodPost, path+"/search", foreignKey.Token, `{"pattern":"repeat"}`, 404)
	edit := func(revision, old, new string) string {
		return `{"revision":` + strconv.Quote(revision) + `,"old_string":` + strconv.Quote(old) +
			`,"new_string":` + strconv.Quote(new) + `,"name":"audit_canary"}`
	}
	body := edit(page.Revision, "  private_canary  \r\nrepeat", "  new_canary  \r\nrepeat")
	call(http.MethodPatch, path, readKey.Token, body, 403)
	call(http.MethodPatch, path, foreignKey.Token, body, 404)
	noop := call(http.MethodPatch, path, writeKey.Token, edit(page.Revision, "tail", "tail"), 200)
	if !strings.Contains(string(noop), `"changed":false`) || decode(noop).Revision != page.Revision {
		t.Fatalf("no-op: %s", noop)
	}
	serviceEvents := func() ([]*core.Record, error) {
		return app.FindRecordsByFilter("activity_events", "resource_id = {:id}", "", 0, 0, map[string]any{"id": svc.Id})
	}
	if events, err := serviceEvents(); err != nil || len(events) != 0 {
		t.Fatalf("reads, denials or no-op produced activity: %v %v", events, err)
	}
	updated := decode(call(http.MethodPatch, path, writeKey.Token, body, 200))
	if updated.Revision == page.Revision || len(updated.Lines) != 6 || updated.Lines[1].Text != "  new_canary  \r" || updated.NextLine != 7 {
		t.Fatalf("edit preview: %+v", updated)
	}
	call(http.MethodPatch, path, writeKey.Token, body, 409)
	call(http.MethodPatch, path, writeKey.Token, edit(updated.Revision, "aa", "bad"), 400)
	call(http.MethodPatch, path, writeKey.Token, edit(updated.Revision, "missing", "bad"), 400)
	call(http.MethodPatch, path, writeKey.Token, edit(updated.Revision, "tail", strings.Repeat("x", maxEditorSourceBytes)), 400)
	if got := plainField(t, app, "services", svc.Id, "source_code"); got != strings.Replace(original, "private_canary", "new_canary", 1) {
		t.Fatalf("saved source: %q", got)
	}
	stored, err := app.FindRecordById("services", svc.Id)
	if err != nil || stored.GetString("release") != release.Id {
		t.Fatalf("active release changed: %v %v", stored, err)
	}
	events, err := serviceEvents()
	if err != nil || len(events) != 5 {
		t.Fatalf("activity events: %v %v", events, err)
	}
	successes := 0
	for _, event := range events {
		if event.GetString("actor_id") != writeKey.ID || event.GetString("resource_id") != svc.Id || event.GetString("action") != "service.source_replaced" {
			t.Fatalf("activity attribution: %s", activityJSON(event))
		}
		if details := activityJSON(event); strings.Contains(details, "canary") || strings.Contains(details, updated.Revision) {
			t.Fatalf("activity leaked edit inputs: %s", details)
		}
		if event.GetString("result") == "succeeded" {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("expected one successful edit, got %d", successes)
	}
	longLine := strings.Repeat("🌱", 3000) + "anchor"
	consoleEdit, err := json.Marshal(map[string]string{"source_code": longLine + "\ntail\n"})
	if err != nil {
		t.Fatal(err)
	}
	call(http.MethodPatch, "/api/collections/services/records/"+svc.Id, token, string(consoleEdit), 200)
	call(http.MethodPatch, path, writeKey.Token, edit(updated.Revision, "tail", "wrong"), 409)
	grep = decode(call(http.MethodPost, path+"/search", readKey.Token, `{"pattern":"anchor$"}`, 200))
	if len(grep.Lines) != 1 || !grep.Lines[0].Truncated || grep.Lines[0].ByteOffset == 0 ||
		!utf8.ValidString(grep.Lines[0].Text) || !strings.Contains(grep.Lines[0].Text, "anchor") {
		t.Fatalf("expected a UTF-8 excerpt around a distant match: %+v", grep)
	}
	start := make(chan struct{})
	statuses := make(chan int, 2)
	var requests sync.WaitGroup
	for _, replacement := range []string{"first", "second"} {
		requests.Go(func() {
			<-start
			statuses <- jsonRequest(t, srv.URL, http.MethodPatch, path, writeKey.Token, edit(grep.Revision, "anchor", replacement)).status
		})
	}
	close(start)
	requests.Wait()
	close(statuses)
	counts := map[int]int{}
	for status := range statuses {
		counts[status]++
	}
	if counts[200] != 1 || counts[409] != 1 {
		t.Fatalf("competing replacements: %v", counts)
	}
	updated = decode(call(http.MethodGet, path, readKey.Token, "", 200))
	app.OnRecordCreate("activity_events").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("result") == "succeeded" {
			return errors.New("event write unavailable")
		}
		return e.Next()
	})
	call(http.MethodPatch, path, writeKey.Token, edit(updated.Revision, "tail", ""), 500)
	if got := decode(call(http.MethodGet, path, readKey.Token, "", 200)); got.Revision != updated.Revision || got.Lines[1].Text != "tail" {
		t.Fatalf("source write survived activity rollback: %+v", got)
	}
}
