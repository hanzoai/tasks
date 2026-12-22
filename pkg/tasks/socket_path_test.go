// Copyright © 2026 Hanzo AI. MIT License.

package tasks

import (
	"os"
	"path/filepath"
	"testing"
)

// TempDir includes the full subtest name, which can exceed the kernel's
// socket limit under long system temporary directories.
func testSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "tasks-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return filepath.Join(dir, "t.sock")
}
