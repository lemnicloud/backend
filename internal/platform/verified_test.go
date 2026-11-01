package platform

import (
	"net/http"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/tests"
)

func TestUnverifiedUsers(t *testing.T) {
	headers := map[string]string{}
	var svcID, nsID string
	factory := func(t testing.TB) *tests.TestApp {
		app := newApp(t)
		svc, _, _ := deployFixture(t, app, 1) // erin's service, in her personal namespace
		svcID, nsID = svc.Id, svc.GetString("namespace")
		erin, _ := app.FindFirstRecordByData("users", "handle", "erin")
		erin.SetVerified(false)
		if err := app.Save(erin); err != nil {
			t.Fatal(err)
		}
		headers["Authorization"] = userToken(t, app, "erin")
		return app
	}
	refused := []string{"isn't verified yet"}
	scenarios := []tests.ApiScenario{
		{
			Name: "an unverified user can still read", Method: http.MethodGet, URL: "/api/collections/services/records",
			Headers: headers, TestAppFactory: factory, ExpectedStatus: 200, ExpectedContent: []string{`"name":"hello"`},
		},
		{
			Name: "but can't create a namespace", Method: http.MethodPost, URL: "/api/collections/namespaces/records",
			Body: strings.NewReader(`{"slug": "acme", "kind": "shared"}`), Headers: headers, TestAppFactory: factory,
			ExpectedStatus: 403, ExpectedContent: refused,
		},
		{
			Name: "or a network", Method: http.MethodPost, URL: "/api/collections/networks/records",
			Headers: headers, TestAppFactory: factory, ExpectedStatus: 403, ExpectedContent: refused,
		},
		{
			Name: "or change a service", Method: http.MethodPatch, URL: "/api/collections/services/records/{svc}",
			Body: strings.NewReader(`{"cell_count": 2}`), Headers: headers, TestAppFactory: factory, ExpectedStatus: 403, ExpectedContent: refused,
		},
		{
			Name: "or deploy", Method: http.MethodPost, URL: "/api/services/{svc}/deploy",
			Body: strings.NewReader(`{}`), Headers: headers, TestAppFactory: factory, ExpectedStatus: 403, ExpectedContent: refused,
		},
		{
			Name: "or set environment variables", Method: http.MethodPut, URL: "/api/services/{svc}/env",
			Body: strings.NewReader(`{"vars": []}`), Headers: headers, TestAppFactory: factory, ExpectedStatus: 403, ExpectedContent: refused,
		},
	}
	for _, s := range scenarios {
		// The service's id is only known once the factory has run.
		url, build := s.URL, s.TestAppFactory
		s.TestAppFactory = func(t testing.TB) *tests.TestApp {
			app := build(t)
			s.URL = strings.ReplaceAll(url, "{svc}", svcID)
			if strings.HasSuffix(url, "/networks/records") {
				s.Body = strings.NewReader(`{"name": "backend", "ip_range": "10.10.0.0/24", "namespace": "` + nsID + `"}`)
			}
			return app
		}
		s.Test(t)
	}
}
