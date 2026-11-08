package platform

import (
	"bytes"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/filesystem"
	"image"
	"image/png"
	"net/http"
	"slices"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestNamespaceMemberManagement(t *testing.T) {
	const (
		namespaceID  = "acmenamespace01"
		ownerMember  = "owner0000000001"
		adminMember  = "admin0000000001"
		devMember    = "dev000000000001"
		targetMember = "target000000001"
	)
	ownerHeaders := map[string]string{}
	adminHeaders := map[string]string{}
	devHeaders := map[string]string{}
	outsiderHeaders := map[string]string{}

	base := func(withTarget bool) func(testing.TB) *tests.TestApp {
		return func(t testing.TB) *tests.TestApp {
			app := newApp(t)
			owner, _ := newUser(t, app, "owner")
			admin, _ := newUser(t, app, "adminuser")
			developer, _ := newUser(t, app, "developer")
			target, _ := newUser(t, app, "target")
			target.Set("name", "Target Person")
			var picture bytes.Buffer
			if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
				t.Fatal(err)
			}
			file, err := filesystem.NewFileFromBytes(picture.Bytes(), "profile_test.png")
			if err != nil {
				t.Fatal(err)
			}
			target.Set("avatar", file)
			if err := app.Save(target); err != nil {
				t.Fatal(err)
			}
			if _, err := newUser(t, app, "outsider"); err != nil {
				t.Fatal(err)
			}
			mustCreate(t, app, "namespaces", map[string]any{"id": namespaceID, "slug": "acme", "kind": "shared"})
			mustCreate(t, app, "namespace_members", map[string]any{"id": ownerMember, "namespace": namespaceID, "user": owner.Id, "role": "owner"})
			mustCreate(t, app, "namespace_members", map[string]any{"id": adminMember, "namespace": namespaceID, "user": admin.Id, "role": "admin"})
			mustCreate(t, app, "namespace_members", map[string]any{"id": devMember, "namespace": namespaceID, "user": developer.Id, "role": "developer"})
			if withTarget {
				mustCreate(t, app, "namespace_members", map[string]any{"id": targetMember, "namespace": namespaceID, "user": target.Id, "role": "developer"})
			}
			ownerHeaders["Authorization"] = userToken(t, app, "owner")
			adminHeaders["Authorization"] = userToken(t, app, "adminuser")
			devHeaders["Authorization"] = userToken(t, app, "developer")
			outsiderHeaders["Authorization"] = userToken(t, app, "outsider")
			return app
		}
	}

	scenarios := []tests.ApiScenario{
		{
			Name: "an owner adds an existing account by handle", Method: http.MethodPost,
			URL: "/api/namespaces/" + namespaceID + "/members", Headers: ownerHeaders,
			Body: strings.NewReader(`{"handle":"@target","role":"developer"}`), TestAppFactory: base(false),
			ExpectedStatus: http.StatusCreated, ExpectedContent: []string{`"role":"developer"`},
			AfterTestFunc: func(t testing.TB, app *tests.TestApp, _ *http.Response) {
				target, _ := app.FindFirstRecordByData("users", "handle", "target")
				member, err := app.FindFirstRecordByFilter("namespace_members", "namespace = {:ns} && user = {:user}", dbx.Params{"ns": namespaceID, "user": target.Id})
				if err != nil || member.GetString("role") != "developer" {
					t.Fatalf("member was not created: %v", err)
				}
				ns, _ := app.FindRecordById("namespaces", namespaceID)
				if !slices.Contains(ns.GetStringSlice("writers"), target.Id) {
					t.Error("new developer was not added to namespace writers")
				}
			},
		},
		{
			Name: "an admin adds a viewer", Method: http.MethodPost,
			URL: "/api/namespaces/" + namespaceID + "/members", Headers: adminHeaders,
			Body: strings.NewReader(`{"handle":"target","role":"viewer"}`), TestAppFactory: base(false),
			ExpectedStatus: http.StatusCreated, ExpectedContent: []string{`"role":"viewer"`},
		},
		{
			Name: "an admin cannot add an owner", Method: http.MethodPost,
			URL: "/api/namespaces/" + namespaceID + "/members", Headers: adminHeaders,
			Body: strings.NewReader(`{"handle":"target","role":"owner"}`), TestAppFactory: base(false),
			ExpectedStatus: http.StatusForbidden, ExpectedContent: []string{"Only an owner"},
		},
		{
			Name: "a developer cannot add a member", Method: http.MethodPost,
			URL: "/api/namespaces/" + namespaceID + "/members", Headers: devHeaders,
			Body: strings.NewReader(`{"handle":"target","role":"viewer"}`), TestAppFactory: base(false),
			ExpectedStatus: http.StatusForbidden, ExpectedContent: []string{"Only an owner or admin"},
		},
		{
			Name: "an outsider cannot discover a namespace", Method: http.MethodPost,
			URL: "/api/namespaces/" + namespaceID + "/members", Headers: outsiderHeaders,
			Body: strings.NewReader(`{"handle":"target","role":"viewer"}`), TestAppFactory: base(false),
			ExpectedStatus: http.StatusNotFound, ExpectedContent: []string{"Namespace not found"},
		},
		{
			Name: "an unknown handle is explained", Method: http.MethodPost,
			URL: "/api/namespaces/" + namespaceID + "/members", Headers: ownerHeaders,
			Body: strings.NewReader(`{"handle":"missing","role":"viewer"}`), TestAppFactory: base(false),
			ExpectedStatus: http.StatusNotFound, ExpectedContent: []string{"No account has that handle"},
		},
		{
			Name: "an existing membership is explained", Method: http.MethodPost,
			URL: "/api/namespaces/" + namespaceID + "/members", Headers: ownerHeaders,
			Body: strings.NewReader(`{"handle":"target","role":"viewer"}`), TestAppFactory: base(true),
			ExpectedStatus: http.StatusBadRequest, ExpectedContent: []string{"already a member"},
		},
		{
			Name: "a member can read names and handles", Method: http.MethodGet,
			URL: "/api/namespaces/" + namespaceID + "/members", Headers: devHeaders,
			TestAppFactory: base(true), ExpectedStatus: http.StatusOK,
			ExpectedContent:    []string{`"avatar_url":"/api/files/`, `profile_test_`, `"name":"Target Person"`, `"handle":"target"`, `"id":"` + targetMember + `"`},
			NotExpectedContent: []string{"example.com", `"email"`},
		},
		{
			Name: "an outsider cannot list members", Method: http.MethodGet,
			URL: "/api/namespaces/" + namespaceID + "/members", Headers: outsiderHeaders,
			TestAppFactory: base(true), ExpectedStatus: http.StatusNotFound,
			ExpectedContent: []string{"Namespace not found"},
		},
		{
			Name: "an admin changes a non-owner role", Method: http.MethodPatch,
			URL: "/api/collections/namespace_members/records/" + targetMember, Headers: adminHeaders,
			Body: strings.NewReader(`{"role":"viewer"}`), TestAppFactory: base(true),
			ExpectedStatus: http.StatusOK, ExpectedContent: []string{`"role":"viewer"`},
		},
		{
			Name: "an admin cannot demote an owner", Method: http.MethodPatch,
			URL: "/api/collections/namespace_members/records/" + ownerMember, Headers: adminHeaders,
			Body: strings.NewReader(`{"role":"admin"}`), TestAppFactory: base(true),
			ExpectedStatus: http.StatusForbidden, ExpectedContent: []string{"Only an owner"},
		},
		{
			Name: "the last owner cannot demote themselves", Method: http.MethodPatch,
			URL: "/api/collections/namespace_members/records/" + ownerMember, Headers: ownerHeaders,
			Body: strings.NewReader(`{"role":"admin"}`), TestAppFactory: base(true),
			ExpectedStatus: http.StatusBadRequest, ExpectedContent: []string{"at least one owner"},
		},
		{
			Name: "an owner promotes another owner", Method: http.MethodPatch,
			URL: "/api/collections/namespace_members/records/" + targetMember, Headers: ownerHeaders,
			Body: strings.NewReader(`{"role":"owner"}`), TestAppFactory: base(true),
			ExpectedStatus: http.StatusOK, ExpectedContent: []string{`"role":"owner"`},
		},
		{
			Name: "an admin removes a non-owner", Method: http.MethodDelete,
			URL: "/api/collections/namespace_members/records/" + targetMember, Headers: adminHeaders,
			TestAppFactory: base(true), ExpectedStatus: http.StatusNoContent,
		},
		{
			Name: "an admin cannot remove an owner", Method: http.MethodDelete,
			URL: "/api/collections/namespace_members/records/" + ownerMember, Headers: adminHeaders,
			TestAppFactory: base(true), ExpectedStatus: http.StatusForbidden, ExpectedContent: []string{"Only an owner"},
		},
		{
			Name: "the last owner cannot be removed", Method: http.MethodDelete,
			URL: "/api/collections/namespace_members/records/" + ownerMember, Headers: ownerHeaders,
			TestAppFactory: base(true), ExpectedStatus: http.StatusBadRequest, ExpectedContent: []string{"at least one owner"},
		},
	}
	for _, scenario := range scenarios {
		scenario.Test(t)
	}
}
