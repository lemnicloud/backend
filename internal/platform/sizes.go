package platform

import (
	"bytes"
	"html/template"
	"strconv"
)

// RenderSizes writes one block per tier group for the landing page. Names and descriptions are escaped.
func RenderSizes(models []Model) (string, error) {
	var buf bytes.Buffer
	if err := sizesTmpl.Execute(&buf, models); err != nil {
		return "", err
	}
	return buf.String(), nil
}

var sizesTmpl = template.Must(template.New("sizes").Funcs(template.FuncMap{
	"cpu": func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) },
}).Parse(`{{if not .}}<p class="mt-8 text-muted-foreground">No sizes are turned on yet.</p>{{else}}{{range .}}<div class="mt-10"><h3 class="text-base">{{.Name}}</h3>{{if .Description}}<p class="mt-1 text-sm text-muted-foreground">{{.Description}}</p>{{end}}<div class="mt-4 overflow-x-auto border border-border"><table class="w-full min-w-[32rem] text-sm"><thead class="border-b border-border bg-muted/40 font-mono text-xs"><tr><th scope="col" class="px-4 py-3 text-left font-medium">Size</th><th scope="col" class="px-4 py-3 text-left font-medium">CPU</th><th scope="col" class="px-4 py-3 text-left font-medium">Memory</th><th scope="col" class="px-4 py-3 text-left font-medium">Price</th></tr></thead><tbody class="font-mono">{{range .Tiers}}<tr class="border-b border-border last:border-0"><th scope="row" class="px-4 py-3 text-left font-medium">{{.Name}}</th><td class="px-4 py-3">{{cpu .CPU}}</td><td class="px-4 py-3">{{.MemoryMB}} MB</td><td class="px-4 py-3 text-muted-foreground">Not set</td></tr>{{end}}</tbody></table></div></div>{{end}}{{end}}`))
