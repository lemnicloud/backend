package platform

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"angelcloud/backend/api"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func TestAdditionalPortValidationAndStableSlots(t *testing.T) {
	app, svc, _ := domainFixture(t)
	svc, _ = app.FindRecordById("services", svc.Id)
	for _, ports := range []any{
		[]additionalPort{{Slot: 0, Port: 9000}},
		[]additionalPort{{Slot: 10, Port: 9000}},
		[]additionalPort{{Slot: 1, Port: 0}},
		[]additionalPort{{Slot: 1, Port: 65536}},
		[]additionalPort{{Slot: 1, Port: svc.GetInt("port")}},
		[]additionalPort{{Slot: 1, Port: 9000}, {Slot: 1, Port: 9001}},
		[]additionalPort{{Slot: 1, Port: 9000}, {Slot: 2, Port: 9000}},
		[]additionalPort{{Slot: 1, Port: 9000, Label: strings.Repeat("a", 65)}},
		map[string]int{"port": 9000},
	} {
		svc.Set("additional_ports", ports)
		if err := app.Save(svc); err == nil {
			t.Errorf("accepted invalid ports %v", ports)
		}
	}
	svc.Set("additional_ports", []additionalPort{{Slot: 9, Port: 9009}, {Slot: 2, Port: 9002}})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	ports := additionalPorts(svc)
	if len(ports) != 2 || ports[0].Slot != 2 || ports[1].Slot != 9 {
		t.Fatalf("unstable slots: %v", ports)
	}
	svc.Set("additional_ports", []additionalPort{{Slot: 9, Port: 9009}})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	if configuredPort(svc, 9) != 9009 || configuredPort(svc, 2) != 0 {
		t.Fatal("removing a slot renumbered ports")
	}
	route := mustCreate(t, app, "service_routes", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "target": svc.Id, "path": "/metrics", "target_port": 9})
	svc.Set("additional_ports", []additionalPort{})
	if err := app.Save(svc); err == nil || !strings.Contains(err.Error(), "/metrics") {
		t.Fatalf("removed referenced slot: %v", err)
	}
	if err := app.Delete(route); err != nil {
		t.Fatal(err)
	}
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	worker := routeTarget(t, app, svc, "jobs", "worker", 0)
	worker, _ = app.FindRecordById("services", worker.Id)
	worker.Set("additional_ports", []additionalPort{{Slot: 1, Port: 9001}})
	if err := app.Save(worker); err == nil {
		t.Fatal("worker accepted additional ports")
	}
	for i := 1; i <= 9; i++ {
		if checkEnvKey(fmt.Sprintf("ADDITIONAL_PORT_%d", i)) == "" {
			t.Fatal("additional port variable is not reserved")
		}
	}
}

func TestCaddyUsesDeployedPortSlots(t *testing.T) {
	app, svc, _ := domainFixture(t)
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("additional_ports", []additionalPort{{Slot: 2, Port: 9090}})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	runner := firstRecordID(t, app, "runners")
	release := func(version, primary, extra int, ip string) *core.Record {
		ports := []additionalPort{}
		if extra > 0 {
			ports = append(ports, additionalPort{Slot: 2, Port: extra})
		}
		rel := mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "version": version, "status": "ready", "runner": runner, "port": primary, "additional_ports": ports})
		cell := mustCreate(t, app, "cells", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "slot": version, "desired_state": "running", "runner": runner, "release": rel.Id, "tier": svc.GetString("tier")})
		setCellState(t, app, cell, "running", ip)
		return rel
	}
	old := release(2, 3000, 0, "100.96.1.3")
	next := release(3, 4000, 9090, "100.96.1.5")
	route := mustCreate(t, app, "service_routes", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "path": "/metrics", "target": svc.Id, "target_port": 2})
	svc.Set("port", 5000)
	svc.Set("additional_ports", []additionalPort{{Slot: 2, Port: 9191}})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	routes, _, _ := renderedHTTPRoutes(t, app)
	primary := mustJSON(routes["http-svc-"+svc.Id].Handle)
	if !strings.Contains(primary, "100.96.1.3:3000") || !strings.Contains(primary, "100.96.1.5:4000") || strings.Contains(primary, ":5000") {
		t.Fatalf("primary uses desired ports: %s", primary)
	}
	extra := mustJSON(routes["http-path-route-"+route.Id].Handle)
	if !strings.Contains(extra, "100.96.1.5:9090") || strings.Contains(extra, "100.96.1.3") || strings.Contains(extra, ":9191") {
		t.Fatalf("additional routing ignores release: %s", extra)
	}
	for _, rel := range []*core.Record{old, next} {
		env, err := serviceEnv(app, svc, rel, map[string]string{"ADDITIONAL_PORT_1": "unconfigured"}, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if env["PORT"] != fmt.Sprint(rel.GetInt("port")) || env["ADDITIONAL_PORT_1"] != "" {
			t.Fatalf("environment not from release: %v", env)
		}
		if rel == next && env["ADDITIONAL_PORT_2"] != "9090" {
			t.Fatal("additional port missing from env")
		}
	}
	// The protocol carries the same deployed additional ports to the runner.
	proto, err := cellProto(api.Cell{ID: "cell", DesiredState: "running", Port: 4000, AdditionalPorts: additionalPortNumbers(next)})
	if err != nil || len(proto.GetAdditionalPorts()) != 1 || proto.GetAdditionalPorts()[0] != 9090 {
		t.Fatalf("protocol lost ports: %v %v", proto, err)
	}
}

func TestServiceRoutesWakeEdgeReconciler(t *testing.T) {
	app, svc, _ := domainFixture(t)
	svc, _ = app.FindRecordById("services", svc.Id)
	p := Register(app)
	changed := p.edgeNotifier.wait()
	route := mustCreate(t, app, "service_routes", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "target": svc.Id, "path": "/self"})
	select {
	case <-changed:
	default:
		t.Fatal("route create did not wake edge")
	}
	changed = p.edgeNotifier.wait()
	if err := app.Delete(route); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("route delete did not wake edge")
	}
}

func TestPortActivityAttributionAndRedaction(t *testing.T) {
	app, svc, _ := domainFixture(t)
	svc, _ = app.FindRecordById("services", svc.Id)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	user, _ := app.FindRecordById("users", ns.GetStringSlice("admins")[0])
	token, _ := user.NewAuthToken()
	path := "/api/collections/services/records/" + svc.Id
	activityCall(t, app, token, "PATCH", path, `{"additional_ports":[{"slot":2,"port":9090,"label":"label_canary"}]}`, 200)
	events, _ := app.FindAllRecords("activity_events")
	if len(events) != 1 {
		t.Fatalf("expected one activity event, got %d", len(events))
	}
	raw, _ := json.Marshal(events[0])
	if events[0].GetString("actor_id") != user.Id || events[0].GetString("namespace") != ns.Id || !strings.Contains(string(raw), "additional_ports") || strings.Contains(string(raw), "label_canary") {
		t.Fatalf("bad activity: %s", raw)
	}
	activityCall(t, app, token, "PATCH", path, `{"additional_ports":[{"slot":2,"port":9090,"label":"label_canary"}]}`, 200)
	events, _ = app.FindAllRecords("activity_events")
	if len(events) != 1 {
		t.Fatal("no-op port save emitted activity")
	}
	activityCall(t, app, token, "POST", "/api/services/"+svc.Id+"/routes", `{"path":"/metrics","target":"`+svc.Id+`","target_port":2}`, 200)
	events, _ = app.FindRecordsByFilter("activity_events", "action = 'route.created'", "", 0, 0)
	if len(events) != 1 || !strings.Contains(events[0].GetString("details"), `"target_port":2`) {
		t.Fatalf("missing route slot activity: %v", events)
	}
}

func TestPortConfigurationReleaseSnapshots(t *testing.T) {
	app, svc, current, runner := reuseFixture(t, "/", "")
	current.Set("additional_ports", []additionalPort{{Slot: 2, Port: 9090}})
	if err := app.Save(current); err != nil {
		t.Fatal(err)
	}
	svc.Set("port", 4000)
	svc.Set("additional_ports", []additionalPort{{Slot: 2, Port: 9191}, {Slot: 9, Port: 9292}})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	dep, err := envRelease(app, svc.Id, "", []string{"EXAMPLE"})
	if err != nil {
		t.Fatal(err)
	}
	envRel, err := app.FindRecordById("releases", dep.GetString("release"))
	if err != nil || configuredPort(envRel, 0) != 3000 || configuredPort(envRel, 2) != 9090 || configuredPort(envRel, 9) != 0 {
		t.Fatalf("environment release applied draft ports: %v %v", envRel, err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	dep, err = startDeploy(app, svc, deployOptions{})
	if err != nil {
		t.Fatal(err)
	}
	deployed, err := app.FindRecordById("releases", dep.GetString("release"))
	if err != nil || configuredPort(deployed, 0) != 4000 || configuredPort(deployed, 2) != 9191 || configuredPort(deployed, 9) != 9292 {
		t.Fatalf("deploy did not snapshot ports: %v %v", deployed, err)
	}
	deployed.Set("status", "ready")
	if err := app.Save(deployed); err != nil {
		t.Fatal(err)
	}
	if err := setRelease(app, svc.Id, deployed); err != nil {
		t.Fatal(err)
	}
	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, cell := range snap.Cells {
		if cell.ReleaseID != deployed.Id {
			continue
		}
		found = true
		if cell.Port != 4000 || len(cell.AdditionalPorts) != 2 || cell.Env["PORT"] != "4000" || cell.Env["ADDITIONAL_PORT_2"] != "9191" || cell.Env["ADDITIONAL_PORT_9"] != "9292" || cell.Env["ADDITIONAL_PORT_1"] != "" {
			t.Fatalf("snapshot lost ports: %+v", cell)
		}
	}
	if !found {
		t.Fatal("no cells on deployed release")
	}
}

func TestRuntimeUpgradeRetainsDeployedPorts(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "")
	saveRecord(t, app, current, map[string]any{"additional_ports": []additionalPort{{Slot: 9, Port: 9090}}})
	saveRecord(t, app, svc, map[string]any{"port": 4000, "additional_ports": []additionalPort{{Slot: 9, Port: 9191}}})
	nextRuntime(t, app, current, "ready")
	upgraded, err := upgradeServiceRuntime(app, svc)
	if err != nil || !upgraded {
		t.Fatalf("upgrade: %v %v", upgraded, err)
	}
	rel := newestRelease(t, app, svc.Id)
	if configuredPort(rel, 0) != 3000 || configuredPort(rel, 9) != 9090 {
		t.Fatalf("upgrade used draft ports: %v", rel.FieldsData())
	}
}

func TestBranchCopiesPortSlots(t *testing.T) {
	f := newBranchFixture(t)
	f.parent, _ = f.app.FindRecordById("services", f.parent.Id)
	f.parent.Set("port", 4000)
	f.parent.Set("additional_ports", []additionalPort{{Slot: 9, Port: 9090, Label: "metrics"}})
	if err := f.app.Save(f.parent); err != nil {
		t.Fatal(err)
	}
	branch := branchFromResult(t, f.app, f.create(t, `{"name":"hello-staging","ref":"staging"}`))
	if configuredPort(branch, 0) != 4000 || configuredPort(branch, 9) != 9090 || additionalPorts(branch)[0].Label != "metrics" {
		t.Fatalf("branch lost slots: %v", branch.FieldsData())
	}
}

func TestPrivateApplicationsRejectAdditionalPorts(t *testing.T) {
	app, web, _ := domainFixture(t)
	tier, _ := app.FindRecordById("tiers", web.GetString("tier"))
	runtime := mustCreate(t, app, "runtimes", map[string]any{"name": "postgres", "application": true, "private": true, "default_port": 5432, "entrypoint": "postgres", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{tierPool(app, tier)}, "enabled": true})
	db := mustCreate(t, app, "services", map[string]any{"namespace": web.GetString("namespace"), "name": "database", "runtime": runtime.Id, "tier": tier.Id, "type": "web"})
	db, _ = app.FindRecordById("services", db.Id)
	db.Set("additional_ports", []additionalPort{{Slot: 1, Port: 9090}})
	if err := app.Save(db); err == nil {
		t.Fatal("private application accepted public additional ports")
	}
}

func TestPortChangesInvalidateBuildReuse(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "make")
	if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
		t.Fatal(err)
	}
	next := newestRelease(t, app, svc.Id)
	next.Set("commit_sha", current.GetString("commit_sha"))
	if !reuseReadyRelease(app, next) {
		t.Fatal("unchanged ports prevented build reuse")
	}
	next.Set("additional_ports", []additionalPort{{Slot: 9, Port: 9090}})
	if reuseReadyRelease(app, next) {
		t.Fatal("port environment change reused the old build")
	}
	next.Set("additional_ports", nil)
	next.Set("port", 4000)
	if reuseReadyRelease(app, next) {
		t.Fatal("primary port change reused the old build")
	}
}
