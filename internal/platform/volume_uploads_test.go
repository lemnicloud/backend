package platform

import (
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestFileUploadChunkMB(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	if got := fileUploadChunkMB(app); got != 0 {
		t.Fatalf("unset = %d, want 0 (one request per file)", got)
	}
	cfg := mustCreate(t, app, "platform_config", map[string]any{"key": fileUploadChunkKey, "scope": "global", "value": 90})
	for value, want := range map[any]int{90: 90, 2: 5, 7.2: 8, 0: 0, -3: 0, 9000: 5120, "lots": 0} {
		cfg.Set("value", value)
		if err := app.Save(cfg); err != nil {
			t.Fatal(err)
		}
		if got := fileUploadChunkMB(app); got != want {
			t.Errorf("%v = %d, want %d", value, got, want)
		}
	}
}
