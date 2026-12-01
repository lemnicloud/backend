package platform

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A probe reaches only the service's platform hostname, reports a redirect instead of following
// it, and returns at most 2 KB of text.
func TestServiceProbe(t *testing.T) {
	app := newApp(t)
	p := &Platform{app: app}
	var asked []string
	p.probeClient = iconServer(t, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Host+r.URL.RequestURI())
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "hello")
		case "/moved":
			http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
		case "/big":
			_, _ = io.WriteString(w, strings.Repeat("é", probeBodyLimit))
		case "/binary":
			_, _ = w.Write([]byte{0xff, 0xfe, 0x00, 0x01})
		case "/slow":
			time.Sleep(200 * time.Millisecond)
		}
	})
	const host = "https://web.erin.apps.test"

	ok := p.probe(context.Background(), host+"/?ref=probe")
	if ok.Status != 200 || ok.Body != "hello" || ok.Headers["content-type"] != "text/plain" || ok.Error != "" || ok.URL != host+"/?ref=probe" {
		t.Fatalf("unexpected probe: %+v", ok)
	}
	moved := p.probe(context.Background(), host+"/moved")
	if moved.Status != http.StatusFound || moved.Headers["location"] != "https://elsewhere.example/" {
		t.Fatalf("redirect not reported: %+v", moved)
	}
	big := p.probe(context.Background(), host+"/big")
	if !big.Truncated || len(big.Body) > probeBodyLimit || !strings.HasPrefix(big.Body, "éé") || strings.ContainsRune(big.Body, '�') {
		t.Fatalf("body not cut at a character boundary: %d bytes, truncated %v", len(big.Body), big.Truncated)
	}
	if binary := p.probe(context.Background(), host+"/binary"); !binary.Binary || binary.Body != "" {
		t.Fatalf("binary body returned as text: %+v", binary)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if slow := p.probe(ctx, host+"/slow"); slow.Error == "" || slow.Status != 0 {
		t.Fatalf("timeout not reported: %+v", slow)
	}
	for _, request := range asked {
		if !strings.HasPrefix(request, "web.erin.apps.test/") {
			t.Fatalf("probe left the service: %q", asked)
		}
	}
}

func TestServiceProbeRoute(t *testing.T) {
	app, svc, _ := domainFixture(t)
	ns := svc.GetString("namespace")
	reader := issueKey(t, app, userToken(t, app, "erin"), ns, levelRead)
	probe := "/api/services/" + svc.Id + "/probe"

	// Nothing listens on the test host's edge, so the probe reports that, with the URL it tried.
	var result probeResult
	if err := json.Unmarshal(activityCall(t, app, reader.Token, "GET", probe+"?path=/health", "", 200), &result); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(result.URL, "https://") || !strings.HasSuffix(result.URL, ".apps.example.com/health") || result.Error == "" {
		t.Fatalf("unexpected result: %+v", result)
	}
	for _, path := range []string{"health", "//evil.example/", "/a b", "https://evil.example/", "/a%0d%0aHost:x"} {
		activityCall(t, app, reader.Token, "GET", probe+"?path="+strings.ReplaceAll(path, " ", "%20"), "", 400)
	}
	stranger, err := newUser(t, app, "probe-stranger")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := app.FindFirstRecordByData("namespaces", "personal_for", stranger.Id)
	outsider := issueKey(t, app, userToken(t, app, "probe-stranger"), other.Id, levelDelete)
	activityCall(t, app, outsider.Token, "GET", probe, "", 404)

	// Probes are rate limited per service: a burst of 10, and the first used one. Refused
	// requests above used none. Probes are read-only and record no activity.
	for range 9 {
		activityCall(t, app, reader.Token, "GET", probe, "", 200)
	}
	activityCall(t, app, reader.Token, "GET", probe, "", 429)
	if events, err := app.FindRecordsByFilter("activity_events", "route ~ '/probe'", "", 0, 0); err != nil || len(events) != 0 {
		t.Fatalf("probes recorded activity: %d, %v", len(events), err)
	}

	// Only web services have a public URL. Reload the service: the fixture's copy predates
	// its saved namespace.
	svc, err = app.FindRecordById("services", svc.Id)
	if err != nil {
		t.Fatal(err)
	}
	svc.Set("type", "worker")
	svc.Set("port", 0)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, reader.Token, "GET", probe, "", 400)
}
