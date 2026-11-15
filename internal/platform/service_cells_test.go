package platform

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestServiceCellMetric(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 2)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	line := func(n int) string {
		return fmt.Sprintf("angelcloud_service_cells{namespace_id=%q,service_id=%q,service=%q,tier=%q} %d\n",
			svc.GetString("namespace"), svc.Id, "hello", tier.GetString("name"), n)
	}
	check := func(n int) {
		t.Helper()
		(&tests.ApiScenario{
			Method: http.MethodGet, URL: "/metrics", ExpectedStatus: http.StatusOK,
			ExpectedContent:       []string{"# TYPE angelcloud_service_cells gauge", line(n)},
			NotExpectedContent:    []string{"angelcloud_s3_"},
			TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
			DisableTestAppCleanup: true,
		}).Test(t)
	}
	check(2)

	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	for _, c := range cells {
		if c.GetString("service") != svc.Id {
			continue
		}
		c.Set("desired_state", "stopped")
		if err := app.Save(c); err != nil {
			t.Fatal(err)
		}
	}
	check(0)
}

func TestRetainServiceCellsKeepsADroppedTierAtZero(t *testing.T) {
	p := &Platform{}
	old := serviceCellSeries{namespaceID: "ns", serviceID: "svc", service: "hello", tier: "ax1"}
	cur := serviceCellSeries{namespaceID: "ns", serviceID: "svc", service: "hello", tier: "ax2"}
	now := time.Now()
	got := p.retainServiceCells(map[serviceCellSeries]int{old: 1}, now)
	if got[old] != 1 {
		t.Fatalf("while running: %+v", got)
	}
	got = p.retainServiceCells(map[serviceCellSeries]int{cur: 1}, now.Add(time.Minute))
	if got[old] != 0 || got[cur] != 1 {
		t.Fatalf("after the tier change: %+v", got)
	}
	got = p.retainServiceCells(map[serviceCellSeries]int{cur: 1}, now.Add(serviceCellZeroFor+time.Minute))
	if _, ok := got[old]; ok || got[cur] != 1 {
		t.Fatalf("after the hour: %+v", got)
	}
}
