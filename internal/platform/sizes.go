package platform

import (
	"bytes"
	"html/template"
	"strconv"
)

// RenderSizes writes one block per tier group for the landing page: the group's name and
// description, then a card per tier. Names and descriptions are escaped. The class names
// are also listed in the frontend's landing.html, so its stylesheet includes them.
func RenderSizes(models []Model) (string, error) {
	var buf bytes.Buffer
	if err := sizesTmpl.Execute(&buf, models); err != nil {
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
}).Parse(`{{if not .}}<p class="mt-8 text-muted-foreground">No sizes are offered yet.</p>{{else}}{{range .}}` +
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
	// Disk and network are secondary, as label and value rows of the same weight.
	`{{if or .DiskReadMBps .DiskWriteMBps .NetUpMbps .NetDownMbps}}<dl class="mt-3 grid w-fit grid-cols-[4rem_auto] items-baseline justify-items-start gap-x-3 gap-y-1 border-t border-border pt-3 text-left text-xs text-muted-foreground">` +
	`{{if or .DiskReadMBps .DiskWriteMBps}}<dt class="uppercase tracking-wide">Disk</dt><dd>Up to {{if .DiskReadMBps}}{{.DiskReadMBps}} MB/s read{{end}}{{if and .DiskReadMBps .DiskWriteMBps}} · {{end}}{{if .DiskWriteMBps}}{{.DiskWriteMBps}} MB/s write{{end}}</dd>{{end}}` +
	`{{if or .NetUpMbps .NetDownMbps}}<dt class="uppercase tracking-wide">Network</dt><dd>Up to {{if .NetDownMbps}}{{.NetDownMbps}} Mbit/s in{{end}}{{if and .NetDownMbps .NetUpMbps}} · {{end}}{{if .NetUpMbps}}{{.NetUpMbps}} Mbit/s out{{end}}</dd>{{end}}` +
	`</dl>{{end}}` +
	`</div>{{end}}</div></div>{{end}}{{end}}`))
