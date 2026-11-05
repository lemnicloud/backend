package platform

import (
	"strings"
	"testing"
)

func TestRenderSizesPricingCatalog(t *testing.T) {
	html, err := RenderSizes([]Model{{
		Name:  `X "special"`,
		Tiers: []ModelTier{{Name: "xp2", CPU: 0.25, MemoryMB: 256, CreditsPerHour: 4000000}},
	}}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`data-model-name="X &#34;special&#34;"`, `data-tier-name="xp2"`,
		`data-cpu="0.25"`, `data-memory-mb="256"`, `data-per-hour="4000000"`,
		`$2.88`, `$0.004`, `data-per-mb-hour="1000"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("pricing catalog missing %s", want)
		}
	}
}
