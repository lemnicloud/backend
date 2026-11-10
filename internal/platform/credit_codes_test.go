package platform

import (
	"encoding/json"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func TestCreditCodes(t *testing.T) {
	app := newApp(t)
	if _, err := newUser(t, app, "erin"); err != nil {
		t.Fatal(err)
	}
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")

	if res := jsonRequest(t, srv.URL, "POST", "/api/collections/users/records", "", `{"email":"pat@example.com","password":"correct horse battery","passwordConfirm":"correct horse battery","handle":"pat","name":"Pat","pending_code":"hello"}`); res.status != 200 {
		t.Fatalf("sign-up: %d %s", res.status, res.body)
	}
	pat, err := app.FindFirstRecordByData("users", "handle", "pat")
	if err != nil {
		t.Fatal(err)
	}
	if pat.GetString("pending_code") != "HELLO" {
		t.Fatalf("pending %q", pat.GetString("pending_code"))
	}
	if res := jsonRequest(t, srv.URL, "PATCH", "/api/collections/users/records/"+pat.Id, userToken(t, app, "pat"), `{"pending_code":"NOPE"}`); res.status != 200 {
		t.Fatalf("update: %d %s", res.status, res.body)
	}
	pat, _ = app.FindRecordById("users", pat.Id)
	if pat.GetString("pending_code") != "HELLO" {
		t.Fatalf("user changed pending code to %q", pat.GetString("pending_code"))
	}

	mustCreate(t, app, "credit_codes", map[string]any{"code": "gift-50", "credits": 2500000000, "active": true, "note": "fifty"})
	card, err := app.FindFirstRecordByData("credit_codes", "code", "GIFT-50")
	if err != nil || card.GetFloat("max_uses") != 1 {
		t.Fatalf("card %v %v", card, err)
	}
	off := mustCreate(t, app, "credit_codes", map[string]any{"code": "later", "credits": 1})
	if res := jsonRequest(t, srv.URL, "POST", "/api/credits/redeem", token, `{"code":"later"}`); res.status != 400 || !strings.Contains(string(res.body), "not active") {
		t.Fatalf("inactive: %d %s", res.status, res.body)
	}
	off.Set("active", true)
	if err := app.Save(off); err != nil {
		t.Fatal(err)
	}

	if res := jsonRequest(t, srv.URL, "POST", "/api/credits/redeem", token, `{"code":"gift-50"}`); res.status != 200 {
		t.Fatalf("gift: %d %s", res.status, res.body)
	}
	var got creditRedeemResult
	if err := json.Unmarshal(res.body, &got); err != nil || got.Credits != 2500000000 {
		t.Fatalf("result %+v %s %v", got, res.body, err)
	}
	if creditsOf(t, app, "erin") != 2500000000 {
		t.Fatalf("erin after gift %v", creditsOf(t, app, "erin"))
	}
	if res := jsonRequest(t, srv.URL, "POST", "/api/credits/redeem", token, `{"code":"GIFT-50"}`); res.status != 400 || !strings.Contains(string(res.body), "already used this code") {
		t.Fatalf("gift again: %d %s", res.status, res.body)
	}
	if _, err := newUser(t, app, "ada"); err != nil {
		t.Fatal(err)
	}
	if res := jsonRequest(t, srv.URL, "POST", "/api/credits/redeem", userToken(t, app, "ada"), `{"code":"GIFT-50"}`); res.status != 400 || !strings.Contains(string(res.body), "used up") {
		t.Fatalf("used up: %d %s", res.status, res.body)
	}
	if res := jsonRequest(t, srv.URL, "POST", "/api/credits/redeem", token, `{"code":"nope"}`); res.status != 400 || !strings.Contains(string(res.body), "Unknown code") {
		t.Fatalf("unknown: %d %s", res.status, res.body)
	}

	// A code typed at sign-up is applied when the email is confirmed, and a bad one does not block that.
	pat.Set("approved", false)
	pat.SetVerified(false)
	if err := app.Save(pat); err != nil {
		t.Fatal(err)
	}
	if res := jsonRequest(t, srv.URL, "POST", "/api/credits/redeem", userToken(t, app, "pat"), `{"code":"later"}`); res.status != 403 {
		t.Fatalf("unapproved: %d %s", res.status, res.body)
	}
	verify, err := pat.NewVerificationToken()
	if err != nil {
		t.Fatal(err)
	}
	if res := jsonRequest(t, srv.URL, "POST", "/api/collections/users/confirm-verification", "", `{"token":"`+verify+`"}`); res.status != 204 {
		t.Fatalf("confirm: %d %s", res.status, res.body)
	}
	pat, _ = app.FindRecordById("users", pat.Id)
	if pat.GetString("pending_code") != "" || !pat.GetBool("approved") || creditsOf(t, app, "pat") != 0 {
		t.Fatalf("pending %q approved %v credits %v", pat.GetString("pending_code"), pat.GetBool("approved"), creditsOf(t, app, "pat"))
	}

	mustCreate(t, app, "credit_codes", map[string]any{"code": "welcome", "credits": 100, "active": true})
	if res := jsonRequest(t, srv.URL, "POST", "/api/collections/users/records", "", `{"email":"sam@example.com","password":"correct horse battery","passwordConfirm":"correct horse battery","handle":"sam","name":"Sam","pending_code":"welcome"}`); res.status != 200 {
		t.Fatalf("sam: %d %s", res.status, res.body)
	}
	sam, _ := app.FindFirstRecordByData("users", "handle", "sam")
	samToken, err := sam.NewVerificationToken()
	if err != nil {
		t.Fatal(err)
	}
	if res := jsonRequest(t, srv.URL, "POST", "/api/collections/users/confirm-verification", "", `{"token":"`+samToken+`"}`); res.status != 204 {
		t.Fatalf("confirm sam: %d %s", res.status, res.body)
	}
	sam, _ = app.FindRecordById("users", sam.Id)
	if sam.GetString("pending_code") != "" || creditsOf(t, app, "sam") != 100 {
		t.Fatalf("sam pending %q credits %v", sam.GetString("pending_code"), creditsOf(t, app, "sam"))
	}

	if res := jsonRequest(t, srv.URL, "POST", "/api/collections/users/records", "", `{"email":"cam@example.com","password":"correct horse battery","passwordConfirm":"correct horse battery","handle":"cam","name":"Cam","pending_code":"gift-50"}`); res.status != 200 {
		t.Fatalf("cam: %d %s", res.status, res.body)
	}
	cam, _ := app.FindFirstRecordByData("users", "handle", "cam")
	camToken, err := cam.NewVerificationToken()
	if err != nil {
		t.Fatal(err)
	}
	if res := jsonRequest(t, srv.URL, "POST", "/api/collections/users/confirm-verification", "", `{"token":"`+camToken+`"}`); res.status != 204 {
		t.Fatalf("confirm cam: %d %s", res.status, res.body)
	}
	cam, _ = app.FindRecordById("users", cam.Id)
	if cam.GetString("pending_code") != "" || creditsOf(t, app, "cam") != 0 {
		t.Fatalf("used-up signup pending %q credits %v", cam.GetString("pending_code"), creditsOf(t, app, "cam"))
	}
	if res := jsonRequest(t, srv.URL, "POST", "/api/credits/redeem", userToken(t, app, "cam"), `{"code":"later"}`); res.status != 200 {
		t.Fatalf("cam gift: %d %s", res.status, res.body)
	}
	if creditsOf(t, app, "cam") != 1 {
		t.Fatalf("cam credits %v", creditsOf(t, app, "cam"))
	}
}

func creditsOf(t *testing.T, app core.App, handle string) float64 {
	t.Helper()
	user, err := app.FindFirstRecordByData("users", "handle", handle)
	if err != nil {
		t.Fatal(err)
	}
	ns, err := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	if err != nil {
		t.Fatal(err)
	}
	return ns.GetFloat("credits")
}
