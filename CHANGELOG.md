# Wego framework changelog

This file tracks the root Go module, `github.com/Jinchenyuan/wego`.
RPC, Scheduler, Messaging and their adapters have independent tags.

## Unreleased — v0.1.0

The [release notes](docs/releases/v0.1.0.md) cover installation, migration
from development snapshots and the module versions used by the framework.

### Added

- Mesa lifecycle management with typed configuration, component factories,
  named resources, readiness, liveness and metrics.
- HTTP and TCP servers, generated RPC contracts, discovery, and optional
  integrations for Messaging, Scheduler, Redis and PostgreSQL.
- A configurable shutdown grace period, HTTP concurrency limits, TCP
  connection limits and checks for installing Wego from a separate Go module.

### Changed since earlier development snapshots

- Mesa drains active work before releasing dependencies. An expired shutdown
  deadline can return control to the caller while cleanup continues.
- Component registration is atomic per batch. A failed constructor closes
  acquired resources, preserves cleanup errors and leaves the runtime stopped.
- Mesa defaults to Info logging. Invalid log levels, non-finite sample rates,
  nil servers and nil RPC or etcd dial options fail preflight.
- HTTP clients must supply a single valid Bearer credential on authenticated
  routes. Gin uses the direct peer address until trusted proxies are configured.
- Logger output is isolated by instance. HTTP panic logs omit raw paths and
  panic values. PostgreSQL query spans and Redis dial spans omit driver error text.
