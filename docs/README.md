# Wego documentation

Start with the [runnable examples](../examples/README.md). All shell commands
in the guides assume the repository root unless a command changes directories.

| Task | Guide |
| --- | --- |
| Review the first framework release | [v0.1.0 release notes (unreleased)](releases/v0.1.0.md) |
| Understand startup, readiness and shutdown | [Mesa architecture](architecture/README.md) |
| Configure dependencies and tracing | [Configuration and telemetry](guides/configuration.md) |
| Generate a proxy and call a provider | [Wego RPC with Mesa and standalone clients](rpc/README.md) |
| Choose routing, codecs and interceptors | [RPC reference](../rpc/README.md) |
| Serve HTTP or TCP and deploy the HTTP example | [Authentication, servers and deployment](guides/http.md) |
| Register components | [Component registry and optional integrations](guides/components.md) |
| Manage one-shot tasks in memory or with a custom store | [Wego Scheduler](../scheduler/README.md) |
| Share persistent tasks across workers | [PostgreSQL Scheduler store](../scheduler/store/postgres/README.md) |
| Register workers and producers with Mesa | [Scheduler integration](guides/scheduler.md) |
| Measure task latency and verify crash recovery | [Scheduler benchmarks and recovery drills](../benchmarks/scheduler/README.md) |
| Publish and consume messages | [Standalone Messaging and Mesa integration](guides/messaging.md) |
| Reproduce CI and verify module releases | [CI and release checks](guides/ci.md) |
| Start local dependencies | [Docker Compose and Apple container](../deploy/README.md) |
| Measure RPC performance | [Benchmark commands](../benchmarks/rpc/README.md) |
| Review past results | [Benchmark archive](benchmarks/README.md) and [RPC optimization history](rpc/optimization-plan.md) |
