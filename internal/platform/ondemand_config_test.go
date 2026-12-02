package platform

import (
	"encoding/json"
	"testing"
)

func TestOnDemandTimeoutConfiguration(t *testing.T) {
	app := newApp(t)
	for key, initial := range map[string]int{onDemandIdleTimeoutKey: 300, onDemandWakeTimeoutKey: 60} {
		r, err := app.FindFirstRecordByData("platform_config", "key", key)
		if err != nil {
			t.Fatal(err)
		}
		value, ok := configNumber(app, key)
		if !ok || value != float64(initial) || r.GetString("scope") != "global" || runnerConfigKey(key) {
			t.Fatalf("unexpected default or runner visibility for %s", key)
		}
		for _, invalid := range []string{"0", "-1", "0.5", "null", `"60"`} {
			r.Set("value", json.RawMessage(invalid))
			if err := app.Save(r); err == nil {
				t.Errorf("accepted %s for %s", invalid, key)
			}
		}
		r.Set("value", 100)
		if err := app.Save(r); (err != nil) != (key == onDemandWakeTimeoutKey) {
			t.Errorf("saving 100 seconds for %s: %v", key, err)
		}
		r.Set("value", 99)
		if err := app.Save(r); err != nil {
			t.Fatal(err)
		}
		r.Set("scope", "runner:abc")
		if err := app.Save(r); err == nil {
			t.Errorf("accepted runner scope for %s", key)
		}
	}
}
