package schedulerbench

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/postgres"
)

// This test only runs as a child of TestRestart. Signal entry after the
// claim transaction is committed, then wait for the parent to kill us.
func TestWorkerChild(t *testing.T) {
	dsn := os.Getenv("WEGO_SCHEDULER_CHILD_DSN")
	if dsn == "" {
		t.Skip("child only")
	}
	b := connect(t, dsn, "public")
	svc := service(t, b.Store, 1, scheduler.WithLeaseDuration(2*time.Second))
	svc.MustHandle("crash", scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
		if task.Attempt != 1 {
			return errors.New("unexpected attempt")
		}
		if err := os.WriteFile(os.Getenv("WEGO_SCHEDULER_MARKER"), []byte(task.ID), 0600); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}))
	start(t, svc)
	check(t, svc.Wait(t.Context()))
}

func crashWorker(t *testing.T, dsn string, b backend) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	svc := service(t, b.Store, 1)
	spec := job("crash")
	spec.Type = "crash"
	spec.Retry.MaxAttempts = 1
	task, err := svc.Schedule(ctx, spec)
	check(t, err)
	marker := t.TempDir() + "/entered"
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkerChild$", "-test.timeout=30s")
	cmd.Env = append(os.Environ(), "WEGO_SCHEDULER_CHILD_DSN="+dsn, "WEGO_SCHEDULER_MARKER="+marker)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	check(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	waitFor(t, 10*time.Second, func() bool {
		data, _ := os.ReadFile(marker)
		return string(data) == task.ID
	})
	check(t, cmd.Process.Kill())
	if cmd.Wait() == nil {
		t.Fatal("child exited normally")
	}
	svc.MustHandle("crash", scheduler.HandlerFunc(func(_ context.Context, item *scheduler.Task) error {
		if item.ID != task.ID || item.Attempt != 2 || item.FailureCount != 0 {
			t.Error("lost identity or spent failure budget")
		}
		return nil
	}))
	start(t, svc)
	waitFor(t, 8*time.Second, func() bool {
		item, err := svc.Get(ctx, spec.Key)
		check(t, err)
		return item.Status == scheduler.StatusSucceeded
	})
	check(t, svc.Stop(ctx))
	verifyIDs(t, b, map[string]string{"crash": task.ID}, 2, 0, scheduler.StatusSucceeded)
	t.Log("recovered worker attempt 2 with zero confirmed failures")
}

func TestRestart(t *testing.T) {
	if os.Getenv("WEGO_SCHEDULER_RUN") != "restart" {
		t.Skip("run.sh restart")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	docker := func(args ...string) string {
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		check(t, err)
		return strings.TrimSpace(string(out))
	}
	// A dedicated container with its own anonymous data volume. Never use
	// WEGO_POSTGRES_TEST_DSN for a crash or a restart.
	id := docker("run", "-d", "-p", "127.0.0.1::5432", "-e", "POSTGRES_PASSWORD=wego_test", "postgres:15.4")
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if out, err := exec.CommandContext(cleanup, "docker", "rm", "-fv", id).CombinedOutput(); err != nil {
			t.Errorf("cleanup %v: %s", err, out)
		}
	})
	connectDB := func() (string, backend) {
		dsn := "postgres://postgres:wego_test@" + docker("port", id, "5432/tcp") + "/postgres?sslmode=disable"
		b := connect(t, dsn, "public")
		waitFor(t, 30*time.Second, func() bool { return b.db.PingContext(ctx) == nil })
		return dsn, b
	}
	dsn, b := connectDB()
	check(t, b.Store.(*postgres.Store).Migrate(ctx))
	crashWorker(t, dsn, b)

	producer := service(t, b.Store, 1)
	ids := map[string]string{}
	for _, key := range []string{"done", "failed", "canceled", "retry", "running", "queued"} {
		spec := job(key)
		spec.Type = key
		item, err := producer.Schedule(ctx, spec)
		check(t, err)
		ids[key] = item.ID
	}
	check(t, producer.Cancel(ctx, "canceled"))
	claim := func(b backend, key string) scheduler.Claim {
		cs, err := b.ClaimDue(ctx, scheduler.ClaimRequest{Namespace: namespace, WorkerID: "worker", Types: []string{key}, Limit: 1, LeaseDuration: 2 * time.Second})
		check(t, err)
		if len(cs) != 1 || cs[0].Task.ID != ids[key] {
			t.Fatal("expected claim", key)
		}
		return cs[0]
	}
	check(t, claim(b, "done").Lease.Complete(ctx))
	check(t, claim(b, "failed").Lease.Fail(ctx, "permanent"))
	due := time.Now().Add(8 * time.Second).UTC().Truncate(time.Microsecond)
	check(t, claim(b, "retry").Lease.Retry(ctx, due, "transient"))
	claim(b, "running")

	// Keep a worker polling an unrelated type while the database is down.
	var failures atomic.Int32
	watcher := service(t, b.Store, 1, scheduler.WithErrorHandler(func(e scheduler.RuntimeError) {
		if e.Operation == "claim" {
			failures.Add(1)
		}
	}))
	watcher.MustHandle("watch", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error { return nil }))
	check(t, watcher.Start(ctx))
	docker("kill", "--signal", "KILL", id)
	var failure *scheduler.RuntimeError
	if err := watcher.Wait(ctx); !errors.As(err, &failure) || failure.Operation != "claim" || failures.Load() != 4 || !errors.Is(watcher.CheckReady(ctx), scheduler.ErrRuntimeFailed) {
		t.Fatal(err, failures.Load())
	}
	check(t, b.db.Close())
	docker("start", id)
	_, after := connectDB()
	check(t, after.Store.(scheduler.HealthChecker).Ping(ctx))
	expected := map[string]scheduler.Status{"done": scheduler.StatusSucceeded, "failed": scheduler.StatusFailed, "canceled": scheduler.StatusCanceled, "retry": scheduler.StatusPending, "running": scheduler.StatusRunning, "queued": scheduler.StatusPending}
	for key, status := range expected {
		item, err := after.Get(ctx, namespace, key)
		check(t, err)
		if item.ID != ids[key] || item.Status != status {
			t.Fatal(key, item)
		}
		if key == "retry" && (!item.RunAt.Equal(due) || item.FailureCount != 1) {
			t.Fatal(item)
		}
	}
	worker := service(t, after.Store, 4)
	for key := range ids {
		worker.MustHandle(key, scheduler.HandlerFunc(func(ctx context.Context, item *scheduler.Task) error {
			if key == "retry" && time.Now().Before(due) {
				t.Error("premature retry")
			}
			if key != "queued" && key != "running" && key != "retry" {
				t.Error("terminal task executed", key)
			}
			return nil
		}))
	}
	start(t, worker)
	waitFor(t, 20*time.Second, func() bool {
		stats, err := after.StoreStats(ctx, namespace)
		check(t, err)
		return stats.Pending+stats.Running == 0
	})
	check(t, worker.Stop(ctx))
	drained(t, after)
	for key, status := range expected {
		item, err := after.Get(ctx, namespace, key)
		check(t, err)
		attempts, failed := 1, 0
		switch key {
		case "running":
			status, attempts = scheduler.StatusSucceeded, 2
		case "retry":
			status, attempts, failed = scheduler.StatusSucceeded, 2, 1
		case "queued":
			status = scheduler.StatusSucceeded
		case "canceled":
			attempts = 0
		case "failed":
			failed = 1
		}
		if item.ID != ids[key] || item.Status != status || item.Attempt != attempts || item.FailureCount != failed {
			t.Fatal(key, item)
		}
	}
	t.Log("database restart preserved all six states and confirmed retry budget")
}
