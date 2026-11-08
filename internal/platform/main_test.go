package platform

import (
	"context"
	"os"
	"testing"

	"angelcloud/backend/api"
)

// Tests don't reach repository hosts: every repository checks out, unless a test installs its
// own p.probeRepo.
func TestMain(m *testing.M) {
	newGitProbe = func(*Platform) gitProbeFunc {
		return func(context.Context, string, api.GitProbe) (api.GitProbeResult, error) {
			return api.GitProbeResult{OK: true}, nil
		}
	}
	os.Exit(m.Run())
}
