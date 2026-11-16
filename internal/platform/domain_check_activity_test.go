package platform

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/miekg/dns"
)

// Exercise DNS preflight and the short activity transaction together, including
// cooldown enforcement and rollback when the activity event cannot commit.
func TestDomainCheckActivityTransaction(t *testing.T) {
	app, svc, domain := domainFixture(t)
	target := domainTarget(app, svc)
	socket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &dns.Server{PacketConn: socket, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		reply := new(dns.Msg)
		reply.SetReply(req)
		if len(req.Question) > 0 {
			reply.Answer = []dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 60}, Target: dns.Fqdn(target)}}
		}
		_ = w.WriteMsg(reply)
	})}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })
	previous := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, socket.LocalAddr().String())
	}}
	t.Cleanup(func() { net.DefaultResolver = previous })
	beforeCheck := time.Now().Add(-time.Minute).UTC().Format(types.DefaultDateLayout)
	domain.Set("last_checked_at", beforeCheck)
	if err := app.Save(domain); err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	user, _ := app.FindRecordById("users", ns.GetStringSlice("writers")[0])
	token, _ := user.NewAuthToken()
	path := "/api/services/" + svc.Id + "/domains/" + domain.Id + "/check"
	activityCall(t, app, token, "POST", path, "", 200)
	stored, _ := app.FindRecordById("domains", domain.Id)
	if stored.GetString("status") != "configuring" || stored.GetString("verified_target") != target {
		t.Fatalf("DNS result not committed: %s", activityJSON(stored))
	}
	events, _ := app.FindAllRecords("activity_events")
	if len(events) != 1 || events[0].GetString("action") != "domain.check_requested" || events[0].GetString("actor_id") != user.Id || events[0].GetString("resource_id") != domain.Id {
		t.Fatalf("wrong check activity: %s", activityJSON(events))
	}
	activityCall(t, app, token, "POST", path, "", 429)

	// Verification and cooldown roll back if the success event cannot commit.
	stored.Set("last_checked_at", beforeCheck)
	stored.Set("verified_at", "")
	stored.Set("verified_target", "")
	stored.Set("status", "pending")
	if err := app.Save(stored); err != nil {
		t.Fatal(err)
	}
	app.OnRecordCreate("activity_events").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("result") != "failed" {
			return errors.New("activity unavailable")
		}
		return e.Next()
	})
	activityCall(t, app, token, "POST", path, "", 500)
	stored, _ = app.FindRecordById("domains", domain.Id)
	if stored.GetString("status") != "pending" || stored.GetString("verified_target") != "" || stored.GetString("last_checked_at") != beforeCheck {
		t.Fatal("verification survived a failed activity transaction")
	}
}

func TestDomainCheckLookupAllowsWritesAndRejectsStaleResults(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "lookup", true: "changed-verification"}[stale], func(t *testing.T) {
			app, svc, domain := domainFixture(t)
			domain.Set("last_checked_at", time.Now().Add(-time.Minute).UTC().Format(types.DefaultDateLayout))
			if err := app.Save(domain); err != nil {
				t.Fatal(err)
			}
			srv := serveApp(t, app)
			entered, release := make(chan struct{}), make(chan struct{})
			var once, unblock sync.Once
			defer unblock.Do(func() { close(release) })
			previous := net.DefaultResolver
			net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				once.Do(func() { close(entered) })
				select {
				case <-release:
					return nil, errors.New("test DNS unavailable")
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}}
			defer func() { net.DefaultResolver = previous }()
			token := userToken(t, app, "erin")
			done := make(chan fileHTTPResult, 1)
			go func() {
				done <- jsonRequest(t, srv.URL, "POST", "/api/services/"+svc.Id+"/domains/"+domain.Id+"/check", token, "")
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("lookup did not start")
			}
			assertBackendWriterAvailable(t, app)
			if stale {
				domain.Set("verification_method", "txt")
				if err := app.Save(domain); err != nil {
					t.Fatal(err)
				}
			}
			unblock.Do(func() { close(release) })
			select {
			case result := <-done:
				if result.status != 200 {
					t.Fatalf("check: %d %s", result.status, result.body)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("lookup did not finish")
			}
			stored, _ := app.FindRecordById("domains", domain.Id)
			want := "attention"
			if stale {
				want = "pending"
			}
			if stored.GetString("status") != want {
				t.Fatalf("status=%s expected=%s", stored.GetString("status"), want)
			}
			events, _ := app.FindAllRecords("activity_events")
			if len(events) != 1 || events[0].GetString("action") != "domain.check_requested" {
				t.Fatal("lookup lost activity")
			}
		})
	}
}
