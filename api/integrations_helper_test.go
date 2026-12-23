package api

import (
	"os"
	"testing"
	"time"

	"github.com/staysup/agentbus/gitmirror"
)

// testMirrors are git mirrors on an os.Root of a temp folder, as the
// command opens control's, on a clock that never moves.
func testMirrors(t *testing.T) *gitmirror.Mirrors {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	m, err := gitmirror.New(root, func() time.Time { return time.Unix(1_800_000_000, 0) },
		func(time.Duration, func()) func() bool { return func() bool { return true } })
	if err != nil {
		t.Fatal(err)
	}
	return m
}
