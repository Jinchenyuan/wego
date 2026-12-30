package scheduler_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestStandaloneModule(t *testing.T) {
	const module = "github.com/Jinchenyuan/wego/scheduler"
	root, err := os.Getwd()
	check(t, err, nil)
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := run(root, "list", "-mod=readonly", "-m", "all"); got != module {
		t.Fatalf("unexpected module dependencies: %s", got)
	}
	if got := run(root, "list", "-mod=readonly", "-deps", "-f", "{{if not .Standard}}{{if not .Module.Main}}{{.ImportPath}}{{end}}{{end}}", "./..."); got != "" {
		t.Fatalf("unexpected non-standard imports: %s", got)
	}

	dir := t.TempDir()
	check(t, os.CopyFS(dir, os.DirFS("testdata/standalone")), nil)
	check(t, os.CopyFS(dir+"/example", os.DirFS("example")), nil)
	run(dir, "mod", "init", "example.com/scheduler-consumer")
	run(dir, "mod", "edit", "-require="+module+"@v0.1.0", "-replace="+module+"="+root)
	run(dir, "test", "-mod=readonly", "-count=1", "./...")
	if got := run(dir, "run", "-mod=readonly", "./example"); got != "handling order-42\nsucceeded" {
		t.Fatalf("unexpected example output: %q", got)
	}
}
