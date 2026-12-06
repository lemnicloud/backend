package platform

import (
	"bytes"
	"html/template"
	"net/url"
	"strconv"
	"strings"
)

// sizePage is the landing sizes block: tier groups, then the volume price.
// PerMBHour is storage.disk_per_mb_hour, in billionths of a dollar. 0 means volumes are free.
// S3PerMBHour is storage.s3_per_mb_hour. S3Month is what a volume with S3 on costs instead, or ""
// when that's the same price.
type sizePage struct {
	Groups []sizeGroup
	// Regions are the regions with tier groups, in order, when there are several: the table
	// gets a switch between them, and shows the first one's groups at first.
	Regions     []sizeRegion
	PerMBHour   float64
	S3PerMBHour float64
	Free        bool
	GBMonth     string
	GBHour      string
	S3Month     string
	// ExportPerMB is storage.export_per_mb. The landing prices an export from it.
	ExportPerMB float64
}

type sizeGroup struct {
	Name        string
	Description string
	Region      string
	// Hidden is true for a region the switch doesn't show at first.
	Hidden bool
	Tiers  []ModelTier
}

type sizeRegion struct {
	Name, DisplayName string
	// Country is the region's ISO 3166-1 alpha-2 code, uppercase, for its flag at
	// /app/assets/flags/<code>.svg (the console's copy of country-flag-icons), or "".
	Country string
}

// countryCode is an ISO 3166-1 alpha-2 code, uppercase, or "" for anything else.
func countryCode(code string) string {
	code = strings.ToUpper(code)
	if len(code) != 2 || code[0] < 'A' || code[0] > 'Z' || code[1] < 'A' || code[1] > 'Z' {
		return ""
	}
	return code
}

// RenderSizes writes the landing's sizes table, a header row per tier group (its name and
// description) and a row per tier, then the volume price. Names and descriptions are
// escaped. The class names are also listed in the frontend's landing.html, so its stylesheet includes them.
// The volume block carries the rates for the frontend's storage slider and export price, and shows
// the storage prices without it.
func RenderSizes(models []Model, perMBHour, s3PerMBHour, exportPerMB float64) (string, error) {
	page := sizePage{PerMBHour: max(perMBHour, 0), S3PerMBHour: max(s3PerMBHour, 0), Free: perMBHour <= 0, ExportPerMB: max(exportPerMB, 0)}
	// A GB is 1024 MB. A month is 30 days.
	perGBHour := func(perMB float64) float64 { return perMB * 1024 / 1000000000 }
	if !page.Free {
		page.GBHour = formatDollars(perGBHour(perMBHour))
		page.GBMonth = formatDollars(perGBHour(perMBHour) * 24 * 30)
	}
	if s3PerMBHour != perMBHour {
		page.S3Month = "Free"
		if s3PerMBHour > 0 {
			page.S3Month = "$" + formatDollars(perGBHour(s3PerMBHour)*24*30) + "/GB/month"
		}
	}
	seen := map[string]bool{}
	for _, m := range models {
		if !seen[m.Region.Name] {
			seen[m.Region.Name] = true
			page.Regions = append(page.Regions, sizeRegion{Name: m.Region.Name, DisplayName: m.Region.DisplayName, Country: countryCode(m.Region.Country)})
		}
		page.Groups = append(page.Groups, sizeGroup{Name: m.Name, Description: m.Description, Region: m.Region.Name, Hidden: m.Region.Name != page.Regions[0].Name, Tiers: m.Tiers})
	}
	if len(page.Regions) < 2 {
		page.Regions = nil
	}
	var buf bytes.Buffer
	if err := sizesTmpl.Execute(&buf, page); err != nil {
		return "", err
	}
	return buf.String(), nil
}

var sizesTmpl = template.Must(template.New("sizes").Funcs(template.FuncMap{
	"cpu": func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) },
	// 512 and MB, or 2 and GB once it's a whole number of gigabytes.
	"memoryValue": func(mb int) string {
		if mb >= 1024 && mb%1024 == 0 {
			return strconv.Itoa(mb / 1024)
		}
		return strconv.Itoa(mb)
	},
	"memoryUnit": func(mb int) string {
		if mb >= 1024 && mb%1024 == 0 {
			return "GB"
		}
		return "MB"
	},
	// Stored credits are billionths of a dollar. A month is 30 days.
	"perHour":  func(stored float64) string { return formatDollars(stored / 1000000000) },
	"perMonth": func(stored float64) string { return formatDollars(stored * 24 * 30 / 1000000000) },
	"rate":     func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) },
	// Two limits as "75 / 50 MiB/s". Zero is no limit. rctl's m is 2^20 bytes.
	"throughput": func(a, b int, unit string) string {
		if a == 0 && b == 0 {
			return "No limit"
		}
		part := func(v int) string {
			if v == 0 {
				return "no limit"
			}
			return strconv.Itoa(v)
		}
		return part(a) + " / " + part(b) + " " + unit
	},
}).Parse(`{{if not .Groups}}<p class="mt-8 text-muted-foreground">No sizes are offered yet.</p>{{else}}` +
	// One table: a header row per tier group, then a row per tier. It scrolls in its own box on
	// a narrow screen.
	// With several regions, a switch between them; the frontend shows the chosen region's groups.
	`{{if .Regions}}<div class="sizes-regions mt-10 inline-flex flex-wrap border bg-card p-0.5" role="radiogroup" aria-label="Region">` +
	`{{range $i, $r := .Regions}}<button type="button" role="radio" class="sizes-region inline-flex h-8 items-center gap-2 px-3 text-sm" data-region="{{.Name}}" aria-checked="{{if eq $i 0}}true{{else}}false{{end}}" tabindex="{{if eq $i 0}}0{{else}}-1{{end}}">` +
	`{{if .Country}}<img class="sizes-flag" src="/app/assets/flags/{{.Country}}.svg" alt="" width="21" height="14">{{end}}{{.DisplayName}}</button>{{end}}</div>{{end}}` +
	`<div class="sizes-scroll {{if .Regions}}mt-4{{else}}mt-10{{end}} overflow-x-auto"><table class="sizes-table w-full border-collapse text-sm">` +
	`<caption class="sr-only">Cell sizes and prices. Monthly prices assume 720 hours.</caption>` +
	`<thead><tr><th scope="col">Name</th><th scope="col">vCPU</th><th scope="col">Memory</th><th scope="col">Disk read/write</th><th scope="col">Network out/in</th><th scope="col">$/hour</th><th scope="col">$/month</th></tr></thead>` +
	`{{range .Groups}}{{$groupName := .Name}}<tbody data-region="{{.Region}}"{{if .Hidden}} hidden{{end}}>` +
	`<tr class="sizes-group"><th scope="rowgroup" colspan="7"><span class="sizes-label"><span class="font-medium">{{.Name}}</span>{{if .Description}}<span class="text-muted-foreground">{{.Description}}</span>{{end}}</span></th></tr>` +
	`{{range .Tiers}}<tr data-tier-name="{{.Name}}" data-model-name="{{$groupName}}" data-cpu="{{cpu .CPU}}" data-memory-mb="{{.MemoryMB}}" data-per-hour="{{rate .CreditsPerHour}}">` +
	`<th scope="row">{{.Name}}</th><td>{{cpu .CPU}}</td><td>{{memoryValue .MemoryMB}} {{memoryUnit .MemoryMB}}</td>` +
	`<td>{{throughput .DiskReadMBps .DiskWriteMBps "MiB/s"}}</td><td>{{throughput .NetUpMbps .NetDownMbps "Mbit/s"}}</td>` +
	`{{if .CreditsPerHour}}<td>${{perHour .CreditsPerHour}}</td><td>${{perMonth .CreditsPerHour}}</td>{{else}}<td>Free</td><td>Free</td>{{end}}` +
	`</tr>{{end}}</tbody>{{end}}</table></div>{{end}}` +
	`<div id="volume-price" class="mt-14 border-t border-border pt-12" data-per-mb-hour="{{rate .PerMBHour}}" data-s3-per-mb-hour="{{rate .S3PerMBHour}}" data-export-per-mb="{{rate .ExportPerMB}}">` +
	`<h3 class="text-xl">Volumes</h3>` +
	`<p class="mt-2 max-w-2xl text-sm text-muted-foreground">Backed by ZFS. You pay for the bytes stored, not the size you reserve.</p>` +
	`<div class="mt-3 flex flex-wrap items-baseline gap-x-2 gap-y-1">{{if .Free}}` +
	`<span class="text-lg font-semibold">Free</span>` +
	`{{else}}` +
	`<span class="text-lg font-semibold">${{.GBMonth}}<span class="text-sm font-normal text-muted-foreground">/GB/month</span></span>` +
	`<span class="text-xs text-muted-foreground">${{.GBHour}}/GB/hour</span>` +
	`{{end}}</div>{{if .S3Month}}<p class="mt-2 text-sm text-muted-foreground">With S3 access: {{.S3Month}}</p>{{end}}</div>`))

// formatDollars keeps at least 2 decimals and at most 6, dropping trailing zeros past the second.
func formatDollars(v float64) string {
	s := strings.TrimRight(strconv.FormatFloat(v, 'f', 6, 64), "0")
	if i := strings.IndexByte(s, '.'); len(s)-i < 3 {
		s += strings.Repeat("0", 3-(len(s)-i))
	}
	return s
}

// runtimePage is the landing's list of what can be deployed, one scrolling row per kind.
type runtimePage struct {
	Runtimes []ModelRuntime
	Apps     []ModelRuntime
}

// RenderRuntimes writes the landing's runtimes and apps. A runtime offered by several tier groups
// is listed once. With nothing on offer it writes nothing, so the page has no empty section. The
// class names are also listed in the frontend's landing.html, so its stylesheet includes them.
func RenderRuntimes(models []Model) (string, error) {
	var page runtimePage
	seen := map[string]bool{}
	for _, m := range models {
		for _, r := range m.Runtimes {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			if r.Application {
				page.Apps = append(page.Apps, r)
			} else {
				page.Runtimes = append(page.Runtimes, r)
			}
		}
	}
	if len(seen) == 0 {
		return "", nil
	}
	var buf bytes.Buffer
	if err := runtimesTmpl.Execute(&buf, page); err != nil {
		return "", err
	}
	return buf.String(), nil
}

var runtimesTmpl = template.Must(template.New("runtimes").Funcs(template.FuncMap{
	"row": func(title string, items []ModelRuntime) map[string]any {
		return map[string]any{"Title": title, "Items": items}
	},
	// docs is the user guide's page for a runtime or an app, named by its slug.
	"docs": func(r ModelRuntime) string {
		if r.Application {
			return "/docs/applications/" + url.PathEscape(r.Slug) + "/"
		}
		return "/docs/runtimes/" + url.PathEscape(r.Slug) + "/"
	},
	"initial": func(name string) string {
		for _, r := range name {
			return strings.ToUpper(string(r))
		}
		return ""
	},
}).Parse(`<section id="runtimes" class="scroll-mt-14 border-b border-border"><div class="mx-auto max-w-7xl px-6 py-16 sm:py-20">
<p class="text-sm font-medium text-primary">Runtimes &amp; apps</p>
<h2 class="mt-2 text-3xl">Bring your code, or start from an app.</h2>
<p class="mt-3 max-w-2xl text-muted-foreground">Deploy your own code on a runtime, or launch a ready-made app without a repository.</p>
{{- define "row"}}<div class="mt-10"><h3 class="text-sm font-medium">{{.Title}}</h3>
<ul class="mt-3 -mx-6 flex snap-x gap-3 overflow-x-auto px-6 pb-3 scroll-px-6">
{{- range .Items}}
<li class="flex w-64 shrink-0 snap-start border bg-card"><a class="flex w-full flex-col p-5" href="{{docs .}}">
{{- if .Icon}}<img class="size-10 object-contain" src="{{.Icon}}" alt="" loading="lazy">{{else}}<span class="inline-flex size-10 items-center justify-center bg-primary/10 font-mono text-sm font-medium text-primary" aria-hidden="true">{{initial .Name}}</span>{{end -}}
<span class="mt-4 font-medium">{{.Name}}</span>
{{- if .Description}}<span class="mt-2 text-sm leading-relaxed text-muted-foreground">{{.Description}}</span>{{end -}}
</a></li>
{{- end}}
</ul></div>{{end -}}
{{- if .Runtimes}}{{template "row" (row "Runtimes" .Runtimes)}}{{end -}}
{{- if .Apps}}{{template "row" (row "Apps" .Apps)}}{{end -}}
</div></section>`))
