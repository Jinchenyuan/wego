# Wego documentation

Start with the [runnable examples](../examples/README.md). All shell commands
in the guides assume the repository root unless a command changes directories.

| Task | Guide |
| --- | --- |
| Understand startup, readiness and shutdown | [Mesa architecture](architecture/README.md) |
| Configure dependencies and tracing | [Configuration and telemetry](guides/configuration.md) |
| Generate a proxy and call a provider | [Wego RPC with Mesa and standalone clients](rpc/README.md) |
| Choose routing, codecs and interceptors | [RPC reference](../rpc/README.md) |
| Serve HTTP or TCP and deploy the HTTP example | [Authentication, servers and deployment](guides/http.md) |
| Register components | [Component registry and optional integrations](guides/components.md) |
| Schedule persistent reminders | [PostgreSQL Reminder](guides/reminder.md) |
| Publish and consume messages | [Standalone Pub/Sub and Mesa integration](guides/pubsub.md) |
| Start local dependencies | [Docker Compose and Apple container](../deploy/README.md) |
| Measure RPC performance | [Benchmark commands](../benchmarks/rpc/README.md) |
| Review past results | [Benchmark archive](benchmarks/README.md) and [RPC optimization history](rpc/optimization-plan.md) |
