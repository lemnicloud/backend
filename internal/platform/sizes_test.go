package platform

import (
	"strings"
	"testing"
)

func TestRenderSizesPricingCatalog(t *testing.T) {
	html, err := RenderSizes([]Model{{
		Name:  `X "special"`,
		Tiers: []ModelTier{{Name: "xp2", CPU: 0.25, MemoryMB: 256, DiskReadMBps: 75, DiskWriteMBps: 50, CreditsPerHour: 4000000}},
	}}, 1000, 1000, 10000)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`data-model-name="X &#34;special&#34;"`, `data-tier-name="xp2"`,
		`data-cpu="0.25"`, `data-memory-mb="256"`, `data-per-hour="4000000"`,
		`$2.88`, `$0.004`, `data-per-mb-hour="1000"`, `data-export-per-mb="10000"`,
		`<th scope="row">xp2</th>`, `<td>256 MB</td>`, `<td>75 / 50 MiB/s</td>`, `<td>No limit</td>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("pricing catalog missing %s", want)
		}
	}
}

func TestRenderSizesShowsADifferentS3Price(t *testing.T) {
	same, err := RenderSizes(nil, 75, 75, 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(same, "With S3 access") {
		t.Error("showed an S3 price equal to the disk price")
	}
	apart, err := RenderSizes(nil, 75, 150, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(apart, "With S3 access: $0.110592/GB/month") {
		t.Errorf("no S3 price in: %s", apart)
	}
	if !strings.Contains(apart, `data-per-mb-hour="75"`) || !strings.Contains(apart, `data-s3-per-mb-hour="150"`) {
		t.Errorf("no rates for the slider in: %s", apart)
	}
}

func TestRenderRuntimes(t *testing.T) {
	html, err := RenderRuntimes([]Model{
		{Runtimes: []ModelRuntime{{ID: "bun", Slug: "bun", Name: "Bun", Description: "<fast>", Icon: "/api/files/x/bun.png"}, {ID: "pg", Slug: "postgresql", Name: "PostgreSQL", Application: true}}},
		{Runtimes: []ModelRuntime{{ID: "bun", Name: "Bun"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="runtimes"`, ">Runtimes</h3>", ">Apps</h3>", `src="/api/files/x/bun.png"`, "&lt;fast&gt;", ">P</span>", `href="/docs/runtimes/bun/"`, `href="/docs/applications/postgresql/"`} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q in %s", want, html)
		}
	}
	if strings.Count(html, ">Bun<") != 1 {
		t.Errorf("a runtime in two groups isn't listed once: %s", html)
	}
	if strings.Index(html, ">Runtimes</h3>") > strings.Index(html, ">Apps</h3>") {
		t.Error("runtimes should come before apps")
	}
	if html, err := RenderRuntimes(nil); err != nil || html != "" {
		t.Fatalf("nothing on offer = %q, %v", html, err)
	}
	html, err = RenderRuntimes([]Model{{Runtimes: []ModelRuntime{{ID: "pg", Name: "PostgreSQL", Application: true}}}})
	if err != nil || strings.Contains(html, ">Runtimes</h3>") {
		t.Fatalf("an empty row was written: %s, %v", html, err)
	}
}

// With several regions, the table gets a switch, and only the first region's groups show.
func TestRenderSizesRegionSwitch(t *testing.T) {
	sgp := ModelRegion{ID: "r1", Name: "sgp1", DisplayName: "Singapore", Country: "SG"}
	jkt := ModelRegion{ID: "r2", Name: "jkt1", DisplayName: "Jakarta", Country: "ID"}
	tier := []ModelTier{{ID: "t", Name: "x1", CPU: 0.5, MemoryMB: 512}}
	html, err := RenderSizes([]Model{{Name: "X", Region: sgp, Tiers: tier}, {Name: "X", Region: jkt, Tiers: tier}}, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`class="sizes-regions`, `data-region="sgp1" aria-checked="true"`, `data-region="jkt1" aria-checked="false"`, `<img class="sizes-flag" src="/app/assets/flags/SG.svg"`, `<tbody data-region="jkt1" hidden>`, `<tbody data-region="sgp1">`} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q in %s", want, html)
		}
	}
	if html, _ := RenderSizes([]Model{{Name: "X", Region: sgp, Tiers: tier}}, 0, 0, 0); strings.Contains(html, "sizes-regions") {
		t.Error("one region needs no switch")
	}
}
