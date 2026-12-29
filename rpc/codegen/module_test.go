package codegen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStandaloneModule(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("testdata/standalone")); err != nil {
		t.Fatal(err)
	}
	run := func(cwd string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(), "GOWORK=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	// Include optional packages and their tests in the dependency check.
	modules := run(root, "list", "-mod=readonly", "-deps", "-test", "-f", "{{with .Module}}{{.Path}}{{end}}", "./...")
	for _, dep := range strings.Fields(modules) {
		switch dep {
		case "github.com/Jinchenyuan/wego", "github.com/gin-gonic/gin", "github.com/uptrace/bun", "github.com/redis/go-redis/v9":
			t.Errorf("unexpected RPC module dependency %s", dep)
		}
	}

	// Only replace RPC. Replacements in a dependency's go.mod don't propagate.
	const rpc = "github.com/Jinchenyuan/wego/rpc"
	run(dir, "mod", "init", "example.org/standalone")
	run(dir, "mod", "edit", "-require="+rpc+"@v0.0.0", "-replace="+rpc+"="+root)
	run(dir, "mod", "tidy")
	run(dir, "generate", "./...")
	run(dir, "test", "-mod=readonly", "-count=1", "./...")
}
