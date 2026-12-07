package platform

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func onDemandSeconds(app core.App, key string, fallback uint32) uint32 {
	if n, ok := configNumber(app, key); ok && n >= 1 && n <= 4294967295 {
		return uint32(n)
	}
	return fallback
}
func setWakeTime(app core.App, id, at string) error {
	_, err := app.DB().Update("services", dbx.Params{"waking_since": at}, dbx.HashExp{"id": id}).Execute()
	return err
}
func configuredOnDemand(s *core.Record) bool {
	return s.GetBool("ondemand") && s.GetString("type") == "web" && s.GetString("desired_state") == "running" && s.GetInt("cell_count") == 1 && s.GetString("release") != ""
}
func onDemandEligible(app core.App, s *core.Record) bool {
	if !configuredOnDemand(s) {
		return false
	}
	rel, err := app.FindRecordById("releases", s.GetString("release"))
	if err != nil || rel.GetString("status") != "ready" {
		return false
	}
	tier, err := app.FindRecordById("tiers", s.GetString("tier"))
	if err != nil {
		return false
	}
	ns, err := app.FindRecordById("namespaces", s.GetString("namespace"))
	return err == nil && (!namespaceOverdrawn(ns) || tier.GetFloat("credits_per_hour") == 0)
}
func wakeService(app core.App, id string) (string, error) {
	result := "rejected"
	err := app.RunInTransaction(func(tx core.App) error {
		s, err := tx.FindRecordById("services", id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !onDemandEligible(tx, s) {
			return nil
		}
		cells, err := tx.FindAllRecords("cells", dbx.HashExp{"service": id, "desired_state": "running"})
		if err != nil {
			return err
		}
		for _, c := range cells {
			if c.GetString("actual_state") == "running" && !c.GetDateTime("ready_at").IsZero() {
				result = "ready"
				return nil
			}
		}
		result = "accepted"
		if s.GetDateTime("waking_since").IsZero() {
			if err := setWakeTime(tx, id, types.NowDateTime().String()); err != nil {
				return err
			}
		}
		return reconcileCells(tx, id)
	})
	return result, err
}
func retireOnDemand(app core.App, id string) error {
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"service": id, "desired_state": "running"})
	if err != nil {
		return err
	}
	for _, c := range cells {
		c.Set("desired_state", "stopped")
		if err := app.Save(c); err != nil {
			return err
		}
	}
	return setWakeTime(app, id, "")
}
func (p *Platform) sleepIdleService(id, allocation string) (bool, error) {
	p.interactiveMu.Lock()
	defer p.interactiveMu.Unlock()
	if p.interactive[id] > 0 {
		return false, nil
	}
	slept := false
	err := p.app.RunInTransaction(func(tx core.App) error {
		svc, err := tx.FindRecordById("services", id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !configuredOnDemand(svc) || !svc.GetDateTime("waking_since").IsZero() {
			return nil
		}
		p.shells.mu.Lock()
		p.shells.dropStaleLocked()
		busy := false
		for _, s := range p.shells.sessions {
			if s.service == id && !s.closed {
				busy = true
				break
			}
		}
		p.shells.mu.Unlock()
		if busy {
			return nil
		}
		n, err := tx.CountRecords("service_operation_runs", dbx.HashExp{"service": id}, dbx.In("status", "running", "queued"))
		if err != nil || n > 0 {
			return err
		}
		cells, err := tx.FindAllRecords("cells", dbx.HashExp{"service": id, "desired_state": "running"})
		if err != nil {
			return err
		}
		for _, c := range cells {
			if c.GetDateTime("ready_at").IsZero() || time.Since(c.GetDateTime("ready_at").Time()) < 5*time.Second {
				return nil
			}
		}
		var ids []string
		for _, cell := range cells {
			ids = append(ids, cell.Id)
		}
		sort.Strings(ids)
		if allocation == "" || strings.Join(ids, ",") != allocation {
			return nil
		}
		// A single edge in the service's region owns the v1 idle timer. Other edges may still have active streams.
		edges, err := tx.CountRecords("edges", dbx.NewExp("length(token_hash)=64"), dbx.HashExp{"region": serviceRegionID(tx, svc)})
		if err != nil || edges != 1 {
			return err
		}
		slept = true
		return retireOnDemand(tx, id)
	})
	return slept, err
}
func (p *Platform) bindOnDemand() {
	p.app.Cron().MustAdd("expireOnDemandWakes", "* * * * *", func() {
		if err := expireOnDemandWakes(p.app, time.Now()); err != nil {
			p.app.Logger().Error("expiring on-demand wakes", "error", err)
		}
	})
}
func expireOnDemandWakes(app core.App, now time.Time) error {
	timeout := time.Duration(onDemandSeconds(app, onDemandWakeTimeoutKey, 60))*time.Second + 30*time.Second
	return app.RunInTransaction(func(tx core.App) error {
		_, err := tx.DB().NewQuery("DELETE FROM ondemand_cell_minimums WHERE until_ms <= {:now}").Bind(dbx.Params{"now": now.UnixMilli()}).Execute()
		if err != nil {
			return err
		}
		rows, err := tx.FindAllRecords("services", dbx.NewExp("waking_since != '' AND waking_since <= {:cutoff}", dbx.Params{"cutoff": now.Add(-timeout).UTC().Format("2006-01-02 15:04:05.000Z")}))
		if err != nil {
			return err
		}
		for _, s := range rows {
			if err := retireOnDemand(tx, s.Id); err != nil {
				return err
			}
			if err := failWakeDeployments(tx, s); err != nil {
				return err
			}
		}
		return nil
	})
}

// failWakeDeployments fails a rollout of the current release that was waiting for
// an on-demand wake that expired. The service is sleeping again, so the new release
// will not start now.
func failWakeDeployments(app core.App, svc *core.Record) error {
	deps, err := app.FindRecordsByFilter("deployments", "service = {:svc} && release = {:rel} && status = 'rolling_out'", "", 0, 0,
		dbx.Params{"svc": svc.Id, "rel": svc.GetString("release")})
	if err != nil {
		return err
	}
	for _, dep := range deps {
		finishDeployment(app, dep, "failed", "The service didn't wake in time. It is sleeping again, and the new release starts on the next request.")
	}
	return nil
}

func interactiveCells(ctx context.Context, app core.App, s *core.Record) ([]*core.Record, error) {
	cells, err := serviceInteractiveCells(app, s)
	if err != nil || len(cells) > 0 || !configuredOnDemand(s) {
		return cells, err
	}
	result, err := wakeService(app, s.Id)
	if err != nil {
		return nil, err
	}
	if result == "rejected" {
		return nil, apis.NewApiError(503, "This service cannot wake right now.", nil)
	}
	ctx, cancel := context.WithTimeout(ctx, shellAttach)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, apis.NewApiError(503, "Timed out waiting for a cell.", nil)
		case <-tick.C:
			cells, err := serviceInteractiveCells(app, s)
			if err != nil || len(cells) > 0 {
				return cells, err
			}
		}
	}
}

// Register before selecting a cell, so an idle report cannot retire it between selection
// and opening a shell ticket or recording an operation run.
func (p *Platform) beginInteractive(id string) func() {
	p.interactiveMu.Lock()
	if p.interactive == nil {
		p.interactive = map[string]int{}
	}
	p.interactive[id]++
	p.interactiveMu.Unlock()
	return func() {
		p.interactiveMu.Lock()
		defer p.interactiveMu.Unlock()
		p.interactive[id]--
		if p.interactive[id] == 0 {
			delete(p.interactive, id)
		}
	}
}
func (p *Platform) interactiveOperation(next func(*core.RequestEvent) error) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		done := p.beginInteractive(e.Request.PathValue("id"))
		defer done()
		return next(e)
	}
}
