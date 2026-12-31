package messaging_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestStandaloneModule(t *testing.T) {
	const module = "github.com/Jinchenyuan/wego/messaging"
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("testdata")); err != nil {
		t.Fatal(err)
	}
	run := func(cwd string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if deps := run(root, "list", "-mod=readonly", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", "."); deps != module+"/internal/ownership\n"+module {
		t.Fatalf("expected only the standalone package and standard library, got %s", deps)
	}
	if deps := run(root, "list", "-mod=readonly", "-deps", "-f", "{{if not .Standard}}{{if not .Module.Main}}{{.ImportPath}}{{end}}{{end}}", "./..."); deps != "" {
		t.Fatalf("unexpected external dependencies: %s", deps)
	}
	// go mod init can default to an older Go version than the dependency requires.
	version := run(root, "list", "-mod=readonly", "-m", "-f", "{{.GoVersion}}")
	run(dir, "mod", "init", "example.org/consumer")
	run(dir, "mod", "edit", "-go="+version, "-require="+module+"@v0.0.0", "-replace="+module+"="+root)
	if got := run(dir, "run", "-mod=readonly", "./standalone"); got != "orders order-1 ff0080\norder-1 1" {
		t.Fatalf("unexpected external consumer output %q", got)
	}
	if got := run(dir, "run", "-mod=readonly", "./memory"); got != "inventory order-1 ff0080 attempt=1\ninventory order-1 ff0080 attempt=2" {
		t.Fatalf("unexpected memory stream output %q", got)
	}
	if got := run(dir, "run", "-mod=readonly", "./runtime"); got != "handle order-1 attempt=1: inventory busy\nprocessed order-1 attempt=2" {
		t.Fatalf("unexpected runtime output %q", got)
	}
}
