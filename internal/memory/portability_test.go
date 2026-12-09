package memory

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// TestWindowsCrossCompile prevents Unix-only locking or directory syncing from
// breaking the Windows amd64 binary without requiring a Windows test runner.
func TestWindowsCrossCompile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("already running on Windows")
	}
	output := filepath.Join(t.TempDir(), "memory.test.exe")
	cmd := exec.Command("go", "test", "-c", "-o", output, ".")
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Windows amd64 cross-compile failed: %v\n%s", err, output)
	}
	if _, err := os.Stat(output); err != nil {
		t.Fatalf("Windows test binary was not produced: %v", err)
	}
}
