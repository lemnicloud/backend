package platform

import (
	"bytes"
	"html/template"
	"strconv"
	"strings"
)

// sizePage is the landing sizes block: tier groups, then the volume price.
// PerMBHour is credits.per_mb_hour, in billionths of a dollar. 0 means volumes are free.
type sizePage struct {
	Groups  []Model
	Free    bool
	GBMonth string
	GBHour  string
}

// RenderSizes writes one block per tier group for the landing page: the group's name and
// description, then a card per tier, then the volume price. Names and descriptions are
// escaped. The class names are also listed in the frontend's landing.html, so its stylesheet includes them.
func RenderSizes(models []Model, perMBHour float64) (string, error) {
	page := sizePage{Groups: models, Free: perMBHour <= 0}
	if !page.Free {
		// A GB is 1024 MB. A month is 30 days.
		perGBHour := perMBHour * 1024 / 1000000000
		page.GBHour = formatDollars(perGBHour)
		page.GBMonth = formatDollars(perGBHour * 24 * 30)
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
}).Parse(`{{if not .Groups}}<p class="mt-8 text-muted-foreground">No sizes are offered yet.</p>{{else}}{{range .Groups}}` +
	`<div class="mt-10">` +
	`<div class="flex flex-wrap items-baseline gap-x-3 gap-y-1"><h3 class="text-lg">{{.Name}}</h3>{{if .Description}}<p class="text-sm text-muted-foreground">{{.Description}}</p>{{end}}</div>` +
	`<div class="mt-4 grid gap-3 sm:grid-cols-2 lg:grid-cols-4">{{range .Tiers}}` +
	`<div class="border border-border bg-background p-4">` +
	`<div class="font-mono text-sm text-muted-foreground">{{.Name}}</div>` +
	// CPU and memory carry the card, at the same size.
	`<div class="mt-3 flex flex-wrap items-baseline gap-x-5 gap-y-1">` +
	`<div class="text-2xl font-semibold tracking-tight">{{cpu .CPU}} <span class="text-sm font-normal text-muted-foreground">vCPU</span></div>` +
	`<div class="text-2xl font-semibold tracking-tight">{{memoryValue .MemoryMB}} <span class="text-sm font-normal text-muted-foreground">{{memoryUnit .MemoryMB}} memory</span></div>` +
	`</div>` +
	`<div class="mt-3 flex flex-wrap items-baseline gap-x-2 gap-y-1">{{if .CreditsPerHour}}` +
	`<span class="text-lg font-semibold">${{perMonth .CreditsPerHour}}<span class="text-sm font-normal text-muted-foreground">/month</span></span>` +
	`<span class="text-xs text-muted-foreground">${{perHour .CreditsPerHour}}/hour</span>` +
	`{{else}}<span class="text-lg font-semibold">Free</span>{{end}}</div>` +
	// Disk and network are secondary, as label and value rows of the same weight.
	`{{if or .DiskReadMBps .DiskWriteMBps .NetUpMbps .NetDownMbps}}<dl class="mt-3 grid grid-cols-[auto_1fr] items-baseline gap-x-4 gap-y-1 border-t border-border pt-3 text-xs text-muted-foreground">` +
	`{{if or .DiskReadMBps .DiskWriteMBps}}<dt class="uppercase tracking-wide">Disk</dt><dd>Up to {{if .DiskReadMBps}}{{.DiskReadMBps}} MB/s read{{end}}{{if and .DiskReadMBps .DiskWriteMBps}} · {{end}}{{if .DiskWriteMBps}}{{.DiskWriteMBps}} MB/s write{{end}}</dd>{{end}}` +
	`{{if or .NetUpMbps .NetDownMbps}}<dt class="uppercase tracking-wide">Network</dt><dd>Up to {{if .NetUpMbps}}{{.NetUpMbps}} Mbit/s out{{end}}{{if and .NetUpMbps .NetDownMbps}} · {{end}}{{if .NetDownMbps}}{{.NetDownMbps}} Mbit/s in{{end}}</dd>{{end}}` +
	`</dl>{{end}}` +
	`</div>{{end}}</div></div>{{end}}{{end}}` +
	`<div class="mt-10 border-t border-border pt-10">` +
	`<h3 class="text-lg">Volumes</h3>` +
	`<p class="mt-2 max-w-2xl text-sm text-muted-foreground">Backed by ZFS. You pay for the bytes stored, not the size you reserve.</p>` +
	`<div class="mt-3 flex flex-wrap items-baseline gap-x-2 gap-y-1">{{if .Free}}` +
	`<span class="text-lg font-semibold">Free</span>` +
	`{{else}}` +
	`<span class="text-lg font-semibold">${{.GBMonth}}<span class="text-sm font-normal text-muted-foreground">/GB/month</span></span>` +
	`<span class="text-xs text-muted-foreground">${{.GBHour}}/GB/hour</span>` +
	`{{end}}</div></div>`))

// formatDollars keeps at least 2 decimals and at most 6, dropping trailing zeros past the second.
func formatDollars(v float64) string {
	s := strings.TrimRight(strconv.FormatFloat(v, 'f', 6, 64), "0")
	if i := strings.IndexByte(s, '.'); len(s)-i < 3 {
		s += strings.Repeat("0", 3-(len(s)-i))
	}
	return s
}
