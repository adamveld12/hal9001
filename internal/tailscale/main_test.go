package tailscale_test

import (
	"os"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	// Inside a git hook GIT_INDEX_FILE is set; a tool the tests start (mise cloning its python plugin) would
	// otherwise write into the committer's index.
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "GIT_") {
			_ = os.Unsetenv(k)
		}
	}
	os.Exit(m.Run())
}
