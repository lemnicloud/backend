package platform

import (
	"slices"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/caddyserver/certmagic"
)

// A namespace gets a services wildcard once it has a web service and an S3 certificate
// once it has an S3 volume. Changing a domain setting changes every subject.
func TestCertificateNeedsFollowWhatExists(t *testing.T) {
	app, svc, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	edge.Set("dns_provider", "cloudflare")
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	slug := ns.GetString("slug")
	subjects := func() []string {
		t.Helper()
		needs, err := certificateNeeds(app, edge)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, n := range needs {
			if n.scope != ns.Id {
				t.Fatalf("%s is encrypted with %s, not its namespace", n.subject, n.scope)
			}
			out = append(out, n.subject)
		}
		return out
	}

	// The custom domain isn't verified, so only the web service counts.
	if got := subjects(); !slices.Equal(got, []string{"*." + slug + ".apps.example.com"}) {
		t.Fatalf("a web service: %v", got)
	}

	// An S3 volume needs the namespace's S3 certificate. A volume without S3 needs nothing.
	setConfig(t, app, storageDomainKey, "s3.example.com")
	setConfig(t, app, "storage.direct_namespaces", []string{ns.Id})
	s3TestVolume(t, app, svc, "plain", false)
	if got := subjects(); len(got) != 1 {
		t.Fatalf("a volume without S3 asked for a certificate: %v", got)
	}
	s3TestVolume(t, app, svc, "files", true)
	needs, _ := certificateNeeds(app, edge)
	storage := slices.IndexFunc(needs, func(n certificateNeed) bool { return n.subject == slug+".s3.example.com" })
	if storage < 0 || !needs[storage].storage || !needs[storage].dns || !slices.Equal(needs[storage].names(), []string{slug + ".s3.example.com", "*." + slug + ".s3.example.com"}) {
		t.Fatalf("an S3 volume: %+v", needs)
	}

	// New domains are new subjects, with nothing else to change.
	setConfig(t, app, "services.domain", "apps.example.net")
	setConfig(t, app, storageDomainKey, "s3.example.net")
	if got := subjects(); !slices.Equal(got, []string{"*." + slug + ".apps.example.net", slug + ".s3.example.net"}) {
		t.Fatalf("after a domain change: %v", got)
	}

	// The needs don't depend on the edge's DNS provider: platform names are DNS-01 only.
	edge.Set("dns_provider", "")
	if got := subjects(); !slices.Equal(got, []string{"*." + slug + ".apps.example.net", slug + ".s3.example.net"}) {
		t.Fatalf("without a DNS provider: %v", got)
	}
	needs, _ = certificateNeeds(app, edge)
	for _, n := range needs {
		if !n.dns {
			t.Fatalf("%s would use HTTP-01", n.subject)
		}
	}
}

// s3TestVolume creates a ready volume in the service's pool, with a runner that has
// heartbeated so the volume can be placed.
func s3TestVolume(t *testing.T, app *tests.TestApp, svc *core.Record, name string, s3 bool) *core.Record {
	t.Helper()
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	runner, err := app.FindRecordById("runners", firstRecordID(t, app, "runners"))
	if err != nil {
		t.Fatal(err)
	}
	runner.Set("last_heartbeat", types.NowDateTime())
	if err = app.Save(runner); err != nil {
		t.Fatal(err)
	}
	return readyVolume(t, app, svc.GetString("namespace"), tierPool(app, tier), name, s3, false)
}

// An expired certificate no edge needs is deleted. A valid one, or one still needed, stays.
func TestPruneCertificatesKeepsWhatIsNeededOrValid(t *testing.T) {
	app, svc, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	edge.Set("dns_provider", "cloudflare")
	ns := svc.GetString("namespace")
	storage := edgeAssetStorage{app, ns}
	ctx := t.Context()
	put := func(host string, notAfter time.Time) string {
		t.Helper()
		chain, key := testCertificate(t, []string{host}, notAfter)
		base := "certificates/acme-test/" + certmagic.StorageKeys.Safe(host) + "/" + certmagic.StorageKeys.Safe(host)
		for ext, value := range map[string]string{".crt": chain, ".key": key, ".json": "{}"} {
			if err := storage.Store(ctx, base+ext, []byte(value)); err != nil {
				t.Fatal(err)
			}
		}
		return base + ".crt"
	}
	needs, err := certificateNeeds(app, edge)
	if err != nil || len(needs) != 1 {
		t.Fatal(needs, err)
	}
	expired := put("old.in.example.com", time.Now().Add(-time.Hour))
	valid := put("valid.in.example.com", time.Now().Add(time.Hour))
	needed := put(needs[0].subject, time.Now().Add(-time.Hour))
	pruneCertificates(ctx, app, []edgeCertificatePlan{{edge, needs}})
	if storage.Exists(ctx, expired) || storage.Exists(ctx, strings.TrimSuffix(expired, ".crt")+".key") {
		t.Fatal("expired certificate kept")
	}
	if !storage.Exists(ctx, valid) || !storage.Exists(ctx, needed) {
		t.Fatal("a valid or needed certificate was deleted")
	}
}
