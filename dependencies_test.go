package wego_test

import (
	"os/exec"
	"strings"
	"testing"
)

// Inspect production imports only. Integration tests may use both drivers.
func TestIntegrationDependencyBoundaries(t *testing.T) {
	const (
		root  = "github.com/Jinchenyuan/wego"
		bun   = "github.com/uptrace/bun"
		redis = "github.com/redis/go-redis"
	)
	core := []string{
		bun, redis, root + "/integration", root + "/messaging", root + "/scheduler",
		root + "/internal/infrastructure/postgres", root + "/internal/infrastructure/redis",
	}
	forbidden := map[string][]string{
		root:                                     core,
		root + "/telemetry":                      core,
		root + "/integration/postgres":           {redis},
		root + "/integration/messaging":          {redis, bun},
		root + "/integration/messaging/redis":    {bun},
		root + "/integration/redis":              {bun},
		root + "/integration/scheduler":          {redis, bun, root + "/scheduler/store/postgres", root + "/integration/postgres"},
		root + "/integration/scheduler/postgres": {redis},
	}
	args := []string{"list", "-mod=readonly", "-f", `{{.ImportPath}} {{join .Deps " "}}`}
	for pkg := range forbidden {
		args = append(args, pkg)
	}
	out, err := exec.CommandContext(t.Context(), "go", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		pkg := fields[0]
		for _, dep := range fields[1:] {
			for _, prefix := range forbidden[pkg] {
				if dep == prefix || strings.HasPrefix(dep, prefix+"/") {
					t.Errorf("%s depends on %s", pkg, dep)
				}
			}
		}
		delete(forbidden, pkg)
	}
	for pkg := range forbidden {
		t.Errorf("missing dependency report for %s", pkg)
	}
}
