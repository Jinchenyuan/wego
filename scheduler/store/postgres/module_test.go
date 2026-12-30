package postgres_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A downstream application must be able to choose its own database/sql
// driver without importing Mesa, Bun or the example's driver.
func TestStandalone(t *testing.T) {
	root, err := os.Getwd()
	check(t, err, nil)
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %v: %v\n%s", args, err, out)
		}
	}
	const core = "github.com/Jinchenyuan/wego/scheduler"
	const adapter = core + "/store/postgres"
	run("mod", "init", "example.com/app")
	run("mod", "edit", "-require="+core+"@v0.1.0", "-require="+adapter+"@v0.1.0",
		"-replace="+core+"="+filepath.Join(root, "../.."), "-replace="+adapter+"="+root)
	check(t, os.WriteFile(filepath.Join(dir, "consumer.go"), []byte(`package app
import (
	"database/sql"
	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/postgres"
)
func New(db *sql.DB)(*scheduler.Service,error) {
	store,err:=postgres.New(db)
	if err!=nil{return nil,err}
	return scheduler.New(scheduler.WithStore(store))
}
`), 0600), nil)
	run("test", "-mod=readonly", "./...")
}
