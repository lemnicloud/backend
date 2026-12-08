package migrations

import (
	"os"
	"sync"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

// testTemplate is one app with every migration applied. Tests get a copy of its data
// directory, so they don't replay the whole migration chain each time.
var (
	testTemplateOnce sync.Once
	testTemplate     *tests.TestApp
	testTemplateErr  error
)

// testDataDir is the data directory of the migrated template app, as a source to copy.
func testDataDir(t testing.TB) string {
	t.Helper()
	testTemplateOnce.Do(func() {
		// NewTestApp clones the given directory and migrates the clone. Starting from an
		// empty one gives the same clean database each test had before.
		dir, err := os.MkdirTemp("", "angelcloud-test-template-*")
		if err != nil {
			testTemplateErr = err
			return
		}
		defer os.RemoveAll(dir)
		testTemplate, testTemplateErr = tests.NewTestApp(dir)
	})
	if testTemplateErr != nil {
		t.Fatal(testTemplateErr)
	}
	return testTemplate.DataDir()
}

func TestMain(m *testing.M) {
	code := m.Run()
	if testTemplate != nil {
		testTemplate.Cleanup()
	}
	os.Exit(code)
}
