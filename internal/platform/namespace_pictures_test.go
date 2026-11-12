package platform

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tools/filesystem"
)

func TestPersonalNamespacePicturesBelongToOwner(t *testing.T) {
	app := newApp(t)
	operator, err := newUser(t, app, "operator")
	if err != nil {
		t.Fatal(err)
	}
	operator.Set("superadmin", true)
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	for _, handle := range []string{"owner", "operator", "nopicture"} {
		user := operator
		if handle != "operator" {
			user, err = newUser(t, app, handle)
			if err != nil {
				t.Fatal(err)
			}
		}
		if handle != "nopicture" {
			file, err := filesystem.NewFileFromBytes(picture.Bytes(), handle+".png")
			if err != nil {
				t.Fatal(err)
			}
			user.Set("avatar", file)
			if err := app.Save(user); err != nil {
				t.Fatal(err)
			}
		}
	}
	srv := serveApp(t, app)
	token := userToken(t, app, "operator")
	res := jsonRequest(t, srv.URL, "GET", "/api/collections/namespaces/records", token, "")
	if res.status != 200 {
		t.Fatalf("list: %d %s", res.status, res.body)
	}
	var list struct {
		Items []struct {
			ID        string `json:"id"`
			Slug      string `json:"slug"`
			AvatarURL string `json:"avatar_url"`
		} `json:"items"`
	}
	if err := json.Unmarshal(res.body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 3 {
		t.Fatalf("got %d namespaces", len(list.Items))
	}
	for _, ns := range list.Items {
		owner, _ := app.FindFirstRecordByData("users", "handle", ns.Slug)
		expected := ""
		if ns.Slug != "nopicture" {
			expected = "/api/files/" + owner.Collection().Id + "/" + owner.Id + "/" + owner.GetString("avatar")
		}
		if ns.AvatarURL != expected {
			t.Fatalf("%s picture = %q, want %q", ns.Slug, ns.AvatarURL, expected)
		}
		view := jsonRequest(t, srv.URL, "GET", "/api/collections/namespaces/records/"+ns.ID, token, "")
		var record struct {
			AvatarURL string `json:"avatar_url"`
		}
		if err := json.Unmarshal(view.body, &record); err != nil {
			t.Fatal(err)
		}
		if view.status != 200 || record.AvatarURL != expected {
			t.Fatalf("view: %d %s", view.status, view.body)
		}
	}
	if strings.Contains(string(res.body), "@example.com") {
		t.Fatal("namespace pictures exposed private account data")
	}
}
