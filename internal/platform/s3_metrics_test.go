package platform

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func metricVolume(col *core.Collection, namespace, id, name string) *core.Record {
	r := core.NewRecord(col)
	r.Id = id
	r.Set("namespace", namespace)
	r.Set("name", name)
	return r
}

func TestS3TransferMetrics(t *testing.T) {
	app := newApp(t)
	col, err := app.FindCollectionByNameOrId("volumes")
	if err != nil {
		t.Fatal(err)
	}
	a := metricVolume(col, "ns-a", "vol-a", "files")
	b := metricVolume(col, "ns-b", "vol-b", "other")
	key := func(v *core.Record) s3TransferSeries {
		return s3TransferSeries{v.GetString("namespace"), v.Id, v.GetString("name")}
	}

	var p Platform
	recv, tx := p.s3Transfers.snapshot()
	if len(recv) != 0 || len(tx) != 0 {
		t.Fatalf("zero value receive=%v transmit=%v", recv, tx)
	}
	p.s3Transfers.addReceive(nil, 5)
	p.s3Transfers.addTransmit(nil, 5)
	p.s3Transfers.addReceive(a, 0)
	p.s3Transfers.addReceive(a, -2)
	p.s3Transfers.addTransmit(a, -1)
	recv, tx = p.s3Transfers.snapshot()
	if len(recv) != 0 || len(tx) != 0 {
		t.Fatalf("non-positive increments receive=%v transmit=%v", recv, tx)
	}

	p.s3Transfers.addReceive(a, 2)
	p.s3Transfers.addReceive(a, 3)
	p.s3Transfers.addTransmit(a, 7)
	p.s3Transfers.addReceive(b, 1)
	recv, tx = p.s3Transfers.snapshot()
	if recv[key(a)] != 5 || tx[key(a)] != 7 || recv[key(b)] != 1 || tx[key(b)] != 0 {
		t.Fatalf("receive=%v transmit=%v", recv, tx)
	}
	if len(recv) != 2 || len(tx) != 1 {
		t.Fatalf("series count receive=%d transmit=%d", len(recv), len(tx))
	}

	recv[key(a)] = 99
	delete(recv, key(b))
	again, _ := p.s3Transfers.snapshot()
	if again[key(a)] != 5 || again[key(b)] != 1 {
		t.Fatalf("snapshot shares the live map: %+v", again)
	}
}

func TestS3TransferMetricsConcurrent(t *testing.T) {
	app := newApp(t)
	col, err := app.FindCollectionByNameOrId("volumes")
	if err != nil {
		t.Fatal(err)
	}
	vols := make([]*core.Record, 8)
	for i := range vols {
		vols[i] = metricVolume(col, "ns", "vol", "files")
	}
	var p Platform
	var wg sync.WaitGroup
	for _, vol := range vols {
		wg.Add(1)
		go func(vol *core.Record) {
			defer wg.Done()
			for range 100 {
				p.s3Transfers.addReceive(vol, 1)
				p.s3Transfers.addTransmit(vol, 2)
			}
		}(vol)
	}
	wg.Wait()
	recv, tx := p.s3Transfers.snapshot()
	key := s3TransferSeries{"ns", "vol", "files"}
	if recv[key] != 800 || tx[key] != 1600 {
		t.Fatalf("receive=%d transmit=%d", recv[key], tx[key])
	}
}

func TestPlatformMetricsS3(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)
	deployFixture(t, app, 1)
	srv := serveApp(t, app)

	getMetrics := func() string {
		t.Helper()
		res, err := http.Get(srv.URL + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("status %d", res.StatusCode)
		}
		if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Fatalf("content-type %q", ct)
		}
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	const s3Header = "# HELP angelcloud_s3_receive_bytes_total "
	body := getMetrics()
	at := strings.Index(body, s3Header)
	if at < 0 || !strings.Contains(body[:at], "# TYPE angelcloud_service_cells gauge") {
		t.Fatalf("metrics:\n%s", body)
	}
	cells := body[:at]
	empty := "" +
		"# HELP angelcloud_s3_receive_bytes_total S3 object payload bytes received from clients by volumes.\n" +
		"# TYPE angelcloud_s3_receive_bytes_total counter\n" +
		"# HELP angelcloud_s3_transmit_bytes_total S3 object payload bytes transmitted from volumes to clients.\n" +
		"# TYPE angelcloud_s3_transmit_bytes_total counter\n"
	if body[at:] != empty {
		t.Fatalf("s3 metrics with no transfers:\n%s", body[at:])
	}
	if strings.Contains(body, "angelcloud_s3_receive_bytes_total{") || strings.Contains(body, "direction=") {
		t.Fatalf("unexpected sample:\n%s", body)
	}

	col, err := app.FindCollectionByNameOrId("volumes")
	if err != nil {
		t.Fatal(err)
	}
	p.s3Transfers.addReceive(metricVolume(col, "a-ns", "v0", "files"), 1)
	p.s3Transfers.addTransmit(metricVolume(col, "a-ns", "v0", "files"), 4)
	p.s3Transfers.addReceive(metricVolume(col, "a-ns", "v2", "other"), 3)
	p.s3Transfers.addReceive(metricVolume(col, "a-ns", "v2", "other"), 0)
	p.s3Transfers.addReceive(metricVolume(col, "ns\"1", "v\\2", "a\"b"), 9)

	body = getMetrics()
	at = strings.Index(body, s3Header)
	if at < 0 || body[:at] != cells {
		t.Fatalf("service cells changed:\n%s", body)
	}
	want := "" +
		"# HELP angelcloud_s3_receive_bytes_total S3 object payload bytes received from clients by volumes.\n" +
		"# TYPE angelcloud_s3_receive_bytes_total counter\n" +
		"angelcloud_s3_receive_bytes_total{namespace_id=\"a-ns\",volume_id=\"v0\",volume=\"files\"} 1\n" +
		"angelcloud_s3_receive_bytes_total{namespace_id=\"a-ns\",volume_id=\"v2\",volume=\"other\"} 3\n" +
		"angelcloud_s3_receive_bytes_total{namespace_id=\"ns\\\"1\",volume_id=\"v\\\\2\",volume=\"a\\\"b\"} 9\n" +
		"# HELP angelcloud_s3_transmit_bytes_total S3 object payload bytes transmitted from volumes to clients.\n" +
		"# TYPE angelcloud_s3_transmit_bytes_total counter\n" +
		"angelcloud_s3_transmit_bytes_total{namespace_id=\"a-ns\",volume_id=\"v0\",volume=\"files\"} 4\n"
	if body[at:] != want {
		t.Fatalf("s3 metrics:\n%s", body[at:])
	}
	if strings.Contains(body, "direction=") {
		t.Fatalf("direction label:\n%s", body)
	}
}
