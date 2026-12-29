# Local infrastructure

Run commands from the repository root. Each directory contains one independent
Compose project and an alternative script for Apple's `container` CLI. Run only
one copy of a given service at a time. These local examples use public sample
credentials, plaintext connections and an insecure Traefik dashboard. Use them
on a trusted development machine and keep published ports off public networks.

| Service | Host ports | Compose container | Apple container | Local settings |
| --- | --- | --- | --- | --- |
| etcd | 2379, plus 2380 on Apple | `etcd`, `etcd-init` | `etcd` | User `root`, password `123456` |
| PostgreSQL | 5432 | `pg_local` | `postgres` | Database `land_contract`, user `user`, password `password` |
| Redis | 6379 | `redis-label` | `redis` | Compose uses loopback with no password. Apple uses `requirepass` in `redis/conf/redis.conf` |
| Traefik | 8081 for HTTP, 8080 for dashboard | `traefik` | `traefik` | Edit the backend addresses in `traefik/dynamic.yml` before starting |

## Docker Compose

Choose the services you need. PostgreSQL executes scripts in `postgres/initdb/`
only when initializing a fresh data directory. See the [Bun example](../examples/postgres/README.md)
for a sample table and queries.

```sh
docker compose -f deploy/postgres/compose.yaml up -d --wait
docker compose -f deploy/redis/compose.yaml up -d
docker compose -f deploy/etcd/compose.yaml up -d
docker compose -f deploy/etcd/compose.yaml logs etcd-init
docker compose -f deploy/etcd/compose.yaml exec etcd etcdctl --user=root:123456 endpoint health
```

Wait for `etcd-init` to exit successfully before connecting. It enables
authentication on a new cluster and checks the credentials on subsequent runs.
If the existing root password differs, update the local init credentials before
starting. The init job does not reset an existing password.

For Traefik, copy the template once and replace its example backend URLs.
The Compose service also reads the Docker socket. Port 8080 conflicts with
the default HTTP example, so choose another `WEGO_HTTP_PORT` for that example.

```sh
cp -n deploy/traefik/dynamic.yml.template deploy/traefik/dynamic.yml
# Edit deploy/traefik/dynamic.yml here.
docker compose -f deploy/traefik/compose.yaml up -d
```

To stop a project, use its Compose file. Bind-mounted data remains on disk.

```sh
docker compose -f deploy/postgres/compose.yaml down
```

To check Mesa's pool settings, telemetry and shutdown against the two local
databases, run the following from the repository root.

```sh
WEGO_POSTGRES_TEST_DSN='postgres://user:password@127.0.0.1:5432/land_contract?sslmode=disable' \
WEGO_REDIS_TEST_ADDR=127.0.0.1:6379 \
go test -race -tags=integration -run 'TestMesa(Postgres|Redis)Resource' ./integration
```

Set `WEGO_REDIS_TEST_PASSWORD` when authentication is enabled and
`WEGO_REDIS_TEST_DB` to select a database other than 15.

## Apple container

Start the container runtime, then run the script for the desired service.
Scripts resolve bind mounts relative to their own directory. Prepare the
Traefik config as above. The scripts preserve existing named containers.

```sh
bash deploy/postgres/container.sh
# In a separate terminal
container stop postgres
container start postgres
```

Use the container names in the table when stopping or restarting other services.
Stopping a log viewer leaves the detached container running. To change mounts,
first back up your data and retire the old container manually.

## Reuse data from the previous layout

Stop the old instance and back up its data before changing mounts. Use the
same service version and runtime. Either copy the directory contents into an
empty destination with ownership preserved or adjust the local bind source to
the existing absolute path. Check the resolved paths with
`docker compose -f deploy/<service>/compose.yaml config` before starting.
The new Compose projects have different project names. An old container may
still reserve its original name or port.

| Previous source | New location |
| --- | --- |
| `third_party/etcd/docker-compose/etcd-data/` | `deploy/etcd/etcd-data/` |
| `third_party/postgres/docker-compose/pgdata/` and `initdb/` | `deploy/postgres/pgdata/` and `deploy/postgres/initdb/` |
| `/apps/redis/datadir/` or `third_party/redis/docker-compose/redis-data/` | `deploy/redis/redis-data/` |
| `third_party/traefik/dynamic.yml` | `deploy/traefik/dynamic.yml` |

The previous Apple etcd script used the launch directory's `etcd-data/`.
Keep Bitnami and CoreOS data directories separate. The previous Apple
PostgreSQL script did not mount `pgdata/`. Export that database from its
original container with `pg_dump` and restore the dump into the new instance
before retiring the old one. The old Compose Redis command did not load the
mounted configuration. It still runs with AOF and no password, now bound
to `127.0.0.1` on the host.
