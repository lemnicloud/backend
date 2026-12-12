package platform

import (
	"errors"
	"slices"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Pages (docs/pages.md): a public static website served from a public S3 volume. A page has a
// hostname in its region's pages domain and a serving policy; its volume holds the files.

func (p *Platform) bindPages() {
	p.app.OnRecordCreateRequest("pages").BindFunc(func(e *core.RecordRequestEvent) error {
		if info, err := e.RequestInfo(); err == nil {
			if _, ok := info.Body["enabled"]; !ok {
				e.Record.Set("enabled", true)
			}
		}
		return e.Next()
	})

	p.app.OnRecordValidate("pages").BindFunc(func(e *core.RecordEvent) error {
		if err := validatePage(e.App, e.Record); err != nil {
			return err
		}
		return e.Next()
	})

	p.app.OnRecordEnrich("pages").BindFunc(func(e *core.RecordEnrichEvent) error {
		e.Record.WithCustomData(true)
		status, reason, _ := pageStatus(e.App, e.Record)
		host := pageHost(e.App, e.Record)
		url := ""
		if host != "" {
			url = "https://" + host
		}
		e.Record.SetRaw("host", host)
		e.Record.SetRaw("url", url)
		e.Record.SetRaw("region_name", recordString(findRegion(e.App, e.Record.GetString("region")), "name"))
		e.Record.SetRaw("volume_name", relationName(e.App, "volumes", e.Record.GetString("volume")))
		e.Record.SetRaw("status", status)
		e.Record.SetRaw("status_reason", reason)
		return e.Next()
	})
}

// normalizePageRoot turns a folder such as "/static/" or "build//site" into "static" or
// "build/site". Empty is the volume's top level. Each segment is a plain file name: no "."
// or "..", no backslash or control characters, at most 200 characters in all.
func normalizePageRoot(raw string) (string, error) {
	var segments []string
	for _, segment := range strings.Split(strings.TrimSpace(raw), "/") {
		if segment == "" {
			continue
		}
		if segment == "." || segment == ".." || strings.Contains(segment, "\\") || strings.IndexFunc(segment, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return "", errors.New("Use a folder path such as static or build/site, without . or .. segments.")
		}
		segments = append(segments, segment)
	}
	root := strings.Join(segments, "/")
	if len(root) > 200 {
		return "", errors.New("Use a folder path of at most 200 characters.")
	}
	return root, nil
}

func validatePage(app core.App, page *core.Record) error {
	root, err := normalizePageRoot(page.GetString("root"))
	if err != nil {
		return validation.Errors{"root": validation.NewError("validation_root", err.Error())}
	}
	page.Set("root", root)
	if !page.IsNew() {
		orig := page.Original()
		for _, field := range []string{"namespace", "name", "region"} {
			if orig.GetString(field) != page.GetString(field) {
				return validation.Errors{field: validation.NewError("validation_immutable", "A page's name and region can't change. Create a new page instead.")}
			}
		}
	}
	if page.IsNew() {
		// "new" is the console's page creation address, /ns/<ns>/pages/new.
		if slices.Contains(reservedServiceNames, page.GetString("name")) || page.GetString("name") == "new" {
			return validation.Errors{"name": validation.NewError("validation_reserved", "This name is reserved.")}
		}
		region := findRegion(app, page.GetString("region"))
		if region == nil || !region.GetBool("enabled") {
			return validation.Errors{"region": validation.NewError("validation_region", "Choose an available region.")}
		}
		if region.GetString("pages_domain") == "" {
			return validation.Errors{"region": validation.NewError("validation_pages_domain", "Pages aren't available in this region.")}
		}
		if !directS3Enabled(app, page.GetString("namespace")) {
			return validation.Errors{"namespace": validation.NewError("validation_direct_s3", "Static sites aren't enabled for this namespace. Contact the platform operator.")}
		}
		if err := checkPageLimits(app, page); err != nil {
			return err
		}
	}
	// Check the volume only when it is connected or changed: a volume made private or without
	// S3 later leaves its page saved, shown as needs_public or needs_s3.
	if page.GetString("volume") != "" && (page.IsNew() || page.Original().GetString("volume") != page.GetString("volume")) {
		if err := validatePageVolume(app, page); err != nil {
			return err
		}
	}
	return nil
}

// validatePageVolume refuses a volume a page can't serve, in the order the console explains.
func validatePageVolume(app core.App, page *core.Record) error {
	fail := func(code, message string) error {
		return validation.Errors{"volume": validation.NewError(code, message)}
	}
	volume, err := app.FindRecordById("volumes", page.GetString("volume"))
	if err != nil || volume.GetString("namespace") != page.GetString("namespace") {
		return fail("validation_volume_namespace", "Choose a volume in this namespace.")
	}
	if volumeRegionID(app, volume) != page.GetString("region") {
		return fail("validation_volume_region", "Choose a volume in the page's region.")
	}
	if volume.GetString("desired_state") == "deleted" {
		return fail("validation_volume_deleted", "This volume is being deleted.")
	}
	if volume.GetString("service") != "" {
		return fail("validation_volume_service", "This volume is attached to a service. Use a standalone volume.")
	}
	if !volume.GetBool("s3") {
		return fail("validation_volume_s3", "Turn on S3 for this volume first.")
	}
	if !volume.GetBool("public") {
		return fail("validation_volume_public", "Make this volume public first.")
	}
	other, err := app.FindFirstRecordByFilter("pages", "volume = {:v} && id != {:id}", dbx.Params{"v": volume.Id, "id": page.Id})
	if err == nil && other != nil {
		return fail("validation_volume_page", "This volume is already connected to page "+other.GetString("name")+".")
	}
	return nil
}

// pageStatus computes a page's status and a reason for people. available reports whether the
// edge should try to serve it; it is true for ready and namespace_restricted.
func pageStatus(app core.App, page *core.Record) (status, reason string, available bool) {
	if !page.GetBool("enabled") {
		return "disabled", "This page is turned off.", false
	}
	ns, err := app.FindRecordById("namespaces", page.GetString("namespace"))
	if err != nil {
		return "volume_unavailable", "The connected volume isn't available right now.", false
	}
	if !directS3Enabled(app, ns.Id) {
		return "needs_direct_s3", "Static sites aren't enabled for this namespace. Contact the platform operator.", false
	}
	if page.GetString("volume") == "" {
		return "unconfigured", "Connect a volume to publish this page.", false
	}
	volume, err := app.FindRecordById("volumes", page.GetString("volume"))
	if err != nil || volume.GetString("namespace") != ns.Id ||
		volume.GetString("desired_state") == "deleted" || volume.GetString("status") != "ready" || volume.GetString("runner") == "" {
		return "volume_unavailable", "The connected volume isn't available right now.", false
	}
	if region := findRegion(app, page.GetString("region")); region == nil || volumeRegionID(app, volume) != region.Id {
		return "volume_wrong_region", "The connected volume is in another region.", false
	}
	if volume.GetString("service") != "" {
		return "volume_in_use", "The connected volume is attached to a service.", false
	}
	if !volume.GetBool("s3") {
		return "needs_s3", "Turn on S3 for the connected volume.", false
	}
	if !volume.GetBool("public") {
		return "needs_public", "Make the connected volume public.", false
	}
	if namespaceOverdrawn(ns) {
		return "namespace_restricted", "Add credits to this namespace to serve this page.", true
	}
	return "ready", "", true
}

// pageHost is a page's public hostname, or "" when its region or namespace is missing.
func pageHost(app core.App, page *core.Record) string {
	domain := pagesDomain(app, page.GetString("region"))
	ns, err := app.FindRecordById("namespaces", page.GetString("namespace"))
	if domain == "" || err != nil || ns.GetString("slug") == "" || page.GetString("name") == "" {
		return ""
	}
	return page.GetString("name") + "." + ns.GetString("slug") + "." + domain
}
