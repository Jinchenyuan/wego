# CI and release checks

The [CI workflow](../../.github/workflows/ci.yml) runs on pushes, pull
requests and manual dispatch. It has read-only repository permissions.
None of the checks create tags or publish modules.

## Reproduce a test job

Each production module has a separate Go 1.26 and 1.27 job. From the
repository root, use the installed toolchain or select a patch release
with `GOTOOLCHAIN`.

```sh
set -e
root=$PWD
for module in . rpc messaging messaging/observe messaging/stream/redis \
              scheduler scheduler/observe scheduler/store/postgres; do
  (cd "$module" && bash "$root/scripts/ci/test-modules.sh")
done
```

The script disables workspaces, checks `go mod tidy -diff` and
`go mod verify`, runs `go vet` and runs uncached tests with the race detector.
The Go 1.26 jobs also check formatting, scan each module with
`govulncheck` and run Messaging and Scheduler smoke tests.

### Real services

Run the discovery suites with Docker and curl installed.

```sh
bash scripts/ci/test-etcd.sh
```

The script starts etcd 3.6.14 on a random loopback port, waits for health
and sets `WEGO_TEST_ETCD` for this run. It runs the registry tests and the
RPC and remote examples. A skipped test or a suite without a passing etcd
test fails the job. The container is removed on exit.

For Redis and PostgreSQL, use disposable instances. The integration tests
write data. CI uses Redis 7.4.0 and PostgreSQL 15. Export the addresses
before running the module loop above, then run the additional root tests.

```sh
export GOWORK=off
export WEGO_REDIS_ADDR=127.0.0.1:6379
export WEGO_REDIS_TEST_ADDR="$WEGO_REDIS_ADDR"
export WEGO_POSTGRES_TEST_DSN='postgres://postgres:wego_test@127.0.0.1:5432/wego_scheduler?sslmode=disable'
go test -race -count=1 -tags=integration -run '^TestMesa(Redis|Postgres)Resource$' ./integration
go test -race -count=1 ./integration/messaging/redis ./benchmarks/messaging ./integration/scheduler/...
```

## Check a release from a separate application

Use Python 3.9+, Git and Go. The checker creates a temporary application
and module cache with no workspace or application-level replacements.
It checks module paths and version pins, runs the README Quick start and
checks for `accepted` on standard output, compiles the integrations,
runs Messaging and Scheduler in memory, generates and compiles an RPC
client, and verifies the selected module versions and checksums.

| Command | What the application uses | When CI runs it |
| --- | --- | --- |
| `python3 scripts/ci/release.py` | Current checkout of all eight modules | Every run |
| `python3 scripts/ci/release.py --published` | Current framework with the seven versions published for its `go.mod` | Manual dispatch |
| `python3 scripts/ci/release.py --tag messaging/v0.1.1` | Published module at the specified tag | Tag push, using the pushed tag |

The checkout check packages Git-tracked files from the working tree in
a temporary file proxy. Add new source files and embedded assets to Git
before running it. Each nested `go.mod` starts a separate archive.
Benchmark comparison modules are excluded. The temporary root version is
`v0.0.0-ci`. Local archives stay in the temporary cache, while published
downloads use the configured Go proxy and checksum settings.

### Release order

1. Update the framework and dependent modules to require the planned
   versions. Run the checkout check before publishing anything.
2. Release changed core modules first (`rpc`, `messaging`, `scheduler`).
   Then release their changed observers and storage adapters. Use
   `<module-directory>/vX.Y.Z` tags. For each submodule tag the checker
   verifies the root pin and builds that published module and its packages
   independently, so unrelated modules can still be awaiting release.
3. Once the new versions are downloadable, run `--published` or manually
   dispatch CI. Resolve any failure before releasing the framework.
4. Use a plain `vX.Y.Z` tag for the framework. The tag check runs the full
   application against the published framework and dependencies.
