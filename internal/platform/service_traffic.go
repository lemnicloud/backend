package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	edgev1 "angelcloud/backend/api/edge/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

type trafficOptions struct {
	BodyLimitBytes uint32 `json:"body_limit_bytes"`
	TimeoutMS      uint32 `json:"timeout_ms"`
	FailureAction  string `json:"failure_action"`
	OversizeAction string `json:"oversize_action"`
}

func nativeTrafficKind(kind string) bool {
	return kind == "crowdsec_ip" || kind == "appsec" || kind == "anubis"
}
func parseTrafficOptions(r *core.Record) (trafficOptions, error) {
	if r.GetString("kind") == "anubis" {
		// Anubis supports only fail-closed forward authentication.
		var config struct {
			Mode string `json:"mode"`
		}
		decoder := json.NewDecoder(strings.NewReader(r.GetString("config")))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&config); err != nil || config.Mode != "forward_auth" {
			return trafficOptions{}, errors.New("Anubis config must specify mode forward_auth.")
		}
		if decoder.Decode(new(any)) != io.EOF {
			return trafficOptions{}, errors.New("Enter one Anubis options object.")
		}
		return trafficOptions{FailureAction: "block"}, nil
	}
	options := trafficOptions{BodyLimitBytes: 65536, TimeoutMS: 200, FailureAction: "allow", OversizeAction: "reject"}
	decoder := json.NewDecoder(strings.NewReader(r.GetString("config")))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&options); err != nil {
		return options, errors.New("Enter a traffic options object with supported fields.")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return options, errors.New("Enter one traffic options object.")
	}
	if options.FailureAction != "allow" && options.FailureAction != "block" {
		return options, errors.New("failure_action must be allow or block.")
	}
	if options.OversizeAction != "reject" && options.OversizeAction != "headers_only" {
		return options, errors.New("oversize_action must be reject or headers_only.")
	}
	if options.BodyLimitBytes < 1 || options.BodyLimitBytes > 65536 {
		return options, errors.New("body_limit_bytes must be between 1 and 65536.")
	}
	if options.TimeoutMS < 10 || options.TimeoutMS > 5000 {
		return options, errors.New("timeout_ms must be between 10 and 5000.")
	}
	return options, nil
}
func validateNativeTraffic(app core.App, r *core.Record) error {
	if _, err := parseTrafficOptions(r); err != nil {
		return validation.Errors{"config": validation.NewError("validation_traffic", err.Error())}
	}
	if r.GetBool("default_enabled") {
		available, err := trafficAvailability(app, "")
		if err != nil {
			return err
		}
		if !available[r.GetString("kind")] {
			return validation.Errors{"default_enabled": validation.NewError("validation_traffic_default", "Configure this capability on all serving edges before making it a default.")}
		}
		n, err := app.CountRecords("edge_configs", dbx.HashExp{"kind": r.GetString("kind"), "default_enabled": true}, dbx.Not(dbx.HashExp{"id": r.Id}))
		if err != nil {
			return err
		}
		if n > 0 {
			return validation.Errors{"default_enabled": validation.NewError("validation_traffic_default", "Only one default profile per traffic capability is allowed.")}
		}
	}
	return nil
}

// trafficAvailability reports which traffic capabilities every serving edge of a region has.
// An empty region means every edge, for platform-wide defaults. On-demand wake needs exactly
// one edge in the region, which owns the idle timer.
func trafficAvailability(app core.App, region string) (map[string]bool, error) {
	available := map[string]bool{"crowdsec_ip": true, "appsec": true, "anubis": true, "ondemand_wake": true}
	var edges []*core.Record
	var err error
	if region == "" {
		edges, err = app.FindAllRecords("edges")
	} else {
		edges, err = app.FindAllRecords("edges", dbx.HashExp{"region": region})
	}
	if err != nil {
		return nil, err
	}
	count := 0
	for _, edge := range edges {
		if len(edge.GetString("token_hash")) != 64 {
			continue
		}
		count++
		var caps []string
		_ = edge.UnmarshalJSONField("traffic_capabilities", &caps)
		for kind := range available {
			available[kind] = available[kind] && slices.Contains(caps, kind)
		}
	}
	if count != 1 {
		available["ondemand_wake"] = false
	}
	if count == 0 {
		for kind := range available {
			available[kind] = false
		}
	}
	return available, nil
}

// compiledServiceTraffic separates edge execution fields from the service's
// persisted profile selections. Anubis remains a route flag on the wire.
type compiledServiceTraffic struct {
	CrowdSec *edgev1.TrafficPolicy
	Anubis   bool
}

func serviceTrafficPolicy(app core.App, svc *core.Record, validateSelection bool) (*compiledServiceTraffic, error) {
	compiled := &compiledServiceTraffic{}
	var policy *edgev1.TrafficPolicy
	seen := map[string]bool{}
	old := svc.Original().GetStringSlice("edge_configs")
	var available map[string]bool
	for _, id := range svc.GetStringSlice("edge_configs") {
		r, err := app.FindRecordById("edge_configs", id)
		if err != nil {
			return nil, err
		}
		kind := r.GetString("kind")
		if validateSelection && !slices.Contains(old, id) {
			if !nativeTrafficKind(kind) {
				return nil, errors.New("This traffic configuration is unavailable.")
			}
			if svc.GetString("type") != "web" {
				return nil, errors.New("Traffic configurations require a public web service.")
			}
			if available == nil {
				available, err = trafficAvailability(app, serviceRegionID(app, svc))
				if err != nil {
					return nil, err
				}
			}
			if !available[kind] {
				return nil, errors.New("The serving edges are not configured for this traffic capability.")
			}
		}
		if !nativeTrafficKind(kind) {
			continue
		}
		if seen[kind] {
			return nil, fmt.Errorf("Choose only one %s profile.", kind)
		}
		seen[kind] = true
		options, err := parseTrafficOptions(r)
		if err != nil {
			return nil, err
		}
		if kind == "anubis" {
			compiled.Anubis = true
			continue
		}
		if policy == nil {
			policy = &edgev1.TrafficPolicy{FailureAction: "allow"}
		}
		if kind == "crowdsec_ip" {
			policy.CrowdsecIp = true
			// The stricter fallback wins when both profiles are selected.
			if options.FailureAction == "block" {
				policy.FailureAction = "block"
			}
		} else {
			policy.Appsec = true
			policy.BodyLimitBytes = options.BodyLimitBytes
			policy.TimeoutMs = options.TimeoutMS
			policy.OversizeAction = options.OversizeAction
			if options.FailureAction == "block" {
				policy.FailureAction = "block"
			}
		}
	}
	compiled.CrowdSec = policy
	return compiled, nil
}
func (p *Platform) serviceTrafficConfigs(e *core.RequestEvent) error {
	svc, err := domainService(e, "readers")
	if err != nil {
		return err
	}
	if svc.GetString("type") != "web" {
		return e.BadRequestError("Traffic configurations require a public web service.", nil)
	}
	available, err := trafficAvailability(e.App, serviceRegionID(e.App, svc))
	if err != nil {
		return err
	}
	configs, err := e.App.FindAllRecords("edge_configs")
	if err != nil {
		return err
	}
	slices.SortFunc(configs, func(a, b *core.Record) int { return strings.Compare(a.GetString("name"), b.GetString("name")) })
	selected := svc.GetStringSlice("edge_configs")
	items := []map[string]any{}
	for _, r := range configs {
		chosen := slices.Contains(selected, r.Id)
		kind := r.GetString("kind")
		if !nativeTrafficKind(kind) && !chosen {
			continue
		}
		reason := ""
		if !nativeTrafficKind(kind) {
			reason = "This legacy configuration is not supported by the current edge."
		} else if !available[kind] {
			reason = "The serving edges are not configured for this capability."
		}
		items = append(items, map[string]any{"id": r.Id, "name": r.GetString("name"), "description": r.GetString("description"), "icon": r.GetString("icon"), "kind": kind, "hidden": r.GetBool("hidden"), "selected": chosen, "available": reason == "", "reason": reason})
	}
	ns, _ := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	canWrite := e.HasSuperuserAuth() || (principalActive(e.App, e.Auth) && canAccess(e.App, e.Auth, ns, "writers"))
	return e.JSON(200, map[string]any{"items": items, "selected": selected, "can_write": canWrite})
}
func checkTrafficCapabilities(snap *edgev1.Snapshot, caps []string) error {
	for _, route := range snap.Routes {
		if route.AnubisEnabled && !slices.Contains(caps, "anubis") {
			return errors.New("edge does not support Anubis")
		}
		p := route.Traffic
		if p != nil && ((p.CrowdsecIp && !slices.Contains(caps, "crowdsec_ip")) || (p.Appsec && !slices.Contains(caps, "appsec"))) {
			return errors.New("edge does not support selected service traffic policy")
		}
	}
	return nil
}
