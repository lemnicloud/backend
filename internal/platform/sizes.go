package platform

import (
	"bytes"
	"html/template"
	"math"
	"strconv"
	"strings"
)

// meterSegments is how many blocks a tier's CPU and memory meters have.
const meterSegments = 10

// sizePage is the landing sizes block: tier groups, then the volume price.
// PerMBHour is storage.disk_per_mb_hour, in billionths of a dollar. 0 means volumes are free.
// S3PerMBHour is storage.s3_per_mb_hour. S3Month is what a volume with S3 on costs instead, or ""
// when that's the same price.
type sizePage struct {
	Groups      []sizeGroup
	PerMBHour   float64
	S3PerMBHour float64
	Free        bool
	GBMonth     string
	GBHour      string
	S3Month     string
}

type sizeGroup struct {
	Name        string
	Description string
	Tiers       []sizeTier
}

// sizeTier is a tier with its CPU and memory meters, one bool per segment, filled against the
// largest tier on offer so cards in different groups compare.
type sizeTier struct {
	ModelTier
	CPUMeter    []bool
	MemoryMeter []bool
}

// RenderSizes writes one block per tier group for the landing page: the group's name and
// description, then a card per tier, then the volume price. Names and descriptions are
// escaped. The class names are also listed in the frontend's landing.html, so its stylesheet includes them.
// The volume block carries the rates for the frontend's storage slider, and shows the prices without it.
func RenderSizes(models []Model, perMBHour, s3PerMBHour float64) (string, error) {
	page := sizePage{PerMBHour: max(perMBHour, 0), S3PerMBHour: max(s3PerMBHour, 0), Free: perMBHour <= 0}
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
	var maxCPU float64
	var maxMemory int
	for _, m := range models {
		for _, t := range m.Tiers {
			maxCPU = max(maxCPU, t.CPU)
			maxMemory = max(maxMemory, t.MemoryMB)
		}
	}
	for _, m := range models {
		group := sizeGroup{Name: m.Name, Description: m.Description}
		for _, t := range m.Tiers {
			group.Tiers = append(group.Tiers, sizeTier{
				ModelTier:   t,
				CPUMeter:    meter(t.CPU, maxCPU),
				MemoryMeter: meter(float64(t.MemoryMB), float64(maxMemory)),
			})
		}
		page.Groups = append(page.Groups, group)
	}
	var buf bytes.Buffer
	if err := sizesTmpl.Execute(&buf, page); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// meter fills at least one segment, so the smallest tier still shows.
func meter(v, top float64) []bool {
	filled := 1
	if top > 0 {
		filled = max(1, int(math.Ceil(v/top*meterSegments)))
	}
	segments := make([]bool, meterSegments)
	for i := range min(filled, meterSegments) {
		segments[i] = true
	}
	return segments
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
}).Parse(`{{if not .Groups}}<p class="mt-8 text-muted-foreground">No sizes are offered yet.</p>{{else}}{{range .Groups}}` +
	`<div class="mt-12">` +
	`<div class="flex flex-wrap items-baseline gap-x-3 gap-y-1"><h3 class="text-xl">{{.Name}}</h3>{{if .Description}}<p class="text-sm text-muted-foreground">{{.Description}}</p>{{end}}</div>` +
	`{{$groupName := .Name}}<div class="mt-4 grid grid-cols-1 gap-3 sm:grid-cols-2 md:grid-cols-3 lg:grid-cols-4">{{range .Tiers}}` +
	`<div class="tier-card border flex flex-col bg-background p-4" data-tier-name="{{.Name}}" data-model-name="{{$groupName}}" data-cpu="{{cpu .CPU}}" data-memory-mb="{{.MemoryMB}}" data-per-hour="{{rate .CreditsPerHour}}">` +
	`<div class="flex items-center justify-between gap-2"><span class="font-mono text-sm font-medium">{{.Name}}</span><span class="brand-gradient size-2" aria-hidden="true"></span></div>` +
	// CPU and memory carry the card, side by side, each over its meter.
	`<div class="mt-4 grid grid-cols-2 gap-4">` +
	`<div><div class="text-2xl font-semibold tracking-tight">{{cpu .CPU}}</div><div class="text-xs text-muted-foreground">vCPU</div>` +
	`<div class="mt-2 flex gap-0.5" aria-hidden="true">{{range .CPUMeter}}<span class="h-1.5 flex-1 {{if .}}bg-primary{{else}}bg-muted{{end}}"></span>{{end}}</div></div>` +
	`<div><div class="text-2xl font-semibold tracking-tight">{{memoryValue .MemoryMB}}</div><div class="text-xs text-muted-foreground">{{memoryUnit .MemoryMB}} memory</div>` +
	`<div class="mt-2 flex gap-0.5" aria-hidden="true">{{range .MemoryMeter}}<span class="h-1.5 flex-1 {{if .}}bg-brand-turquoise{{else}}bg-muted{{end}}"></span>{{end}}</div></div>` +
	`</div>` +
	// Disk and network are secondary, as label and value rows of the same weight.
	`{{if or .DiskReadMBps .DiskWriteMBps .NetUpMbps .NetDownMbps}}<dl class="mt-4 grid grid-cols-[auto_1fr] items-baseline gap-x-3 gap-y-1 text-xs text-muted-foreground">` +
	`{{if or .DiskReadMBps .DiskWriteMBps}}<dt class="uppercase tracking-wide">Disk</dt><dd>{{if .DiskReadMBps}}<span class="block">{{.DiskReadMBps}} MB/s read</span>{{end}}{{if .DiskWriteMBps}}<span class="block">{{.DiskWriteMBps}} MB/s write</span>{{end}}</dd>{{end}}` +
	`{{if or .NetUpMbps .NetDownMbps}}<dt class="uppercase tracking-wide">Network</dt><dd>{{if .NetUpMbps}}<span class="block">{{.NetUpMbps}} Mbit/s out</span>{{end}}{{if .NetDownMbps}}<span class="block">{{.NetDownMbps}} Mbit/s in</span>{{end}}</dd>{{end}}` +
	`</dl>{{end}}` +
	// The price sits at the bottom, so prices line up across a row of cards.
	`<div class="mt-auto pt-4"><div class="flex flex-wrap items-baseline justify-between gap-x-2 gap-y-1 border-t border-border pt-3">{{if .CreditsPerHour}}` +
	`<span class="text-lg font-semibold">${{perMonth .CreditsPerHour}}<span class="text-sm font-normal text-muted-foreground">/month</span></span>` +
	`<span class="text-xs text-muted-foreground">${{perHour .CreditsPerHour}}/hour</span>` +
	`{{else}}<span class="text-lg font-semibold">Free</span>{{end}}</div></div>` +
	`</div>{{end}}</div></div>{{end}}{{end}}` +
	`<div id="volume-price" class="mt-14 border-t border-border pt-12" data-per-mb-hour="{{rate .PerMBHour}}" data-s3-per-mb-hour="{{rate .S3PerMBHour}}">` +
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
<li class="flex w-64 shrink-0 snap-start flex-col border bg-card p-5">
{{- if .Icon}}<img class="size-10 object-contain" src="{{.Icon}}" alt="" loading="lazy">{{else}}<span class="inline-flex size-10 items-center justify-center bg-primary/10 font-mono text-sm font-medium text-primary" aria-hidden="true">{{initial .Name}}</span>{{end -}}
<span class="mt-4 font-medium">{{.Name}}</span>
{{- if .Description}}<span class="mt-2 text-sm leading-relaxed text-muted-foreground">{{.Description}}</span>{{end -}}
</li>
{{- end}}
</ul></div>{{end -}}
{{- if .Runtimes}}{{template "row" (row "Runtimes" .Runtimes)}}{{end -}}
{{- if .Apps}}{{template "row" (row "Apps" .Apps)}}{{end -}}
</div></section>`))
