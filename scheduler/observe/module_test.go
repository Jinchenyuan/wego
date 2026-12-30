package observe_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Run the public example in an application that has no Wego root module,
// workspace or network access. Its dependencies are cached by go test.
func TestStandalone(t *testing.T) {
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("example")); err != nil {
		t.Fatal(err)
	}
	// A cold CI cache may have the modules without checksum database
	// lookups. Reuse the adapter's verified sums for this offline check.
	sums, err := os.ReadFile("go.sum")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), sums, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	const core = "github.com/Jinchenyuan/wego/scheduler"
	const adapter = core + "/observe"
	run("mod", "init", "example.com/observer")
	run("mod", "edit", "-require="+adapter+"@v0.1.0",
		"-replace="+core+"="+filepath.Dir(root), "-replace="+adapter+"="+root)
	out := run("run", "-mod=mod", ".")
	if !strings.Contains(out, "wego_scheduler_executions_total{") || !strings.Contains(out, "attempt 1 trace") {
		t.Fatalf("unexpected external example output: %s", out)
	}
}
