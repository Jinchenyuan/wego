# PostgreSQL with Bun

From the repository root, start the [local PostgreSQL service](../../deploy/README.md)
and wait for it to become healthy. Create a table in the example database.

```sh
docker compose -f deploy/postgres/compose.yaml up -d --wait
docker compose -f deploy/postgres/compose.yaml exec -T postgres psql -U user -d land_contract <<'SQL'
CREATE TABLE IF NOT EXISTS users (
    id BIGSERIAL PRIMARY KEY,
    name TEXT NOT NULL,
    email TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL
);
SQL
go run ./examples/postgres
```

Each run inserts one user, prints its ID and updates the email for that ID.
Rows remain in the database. To use another development database, create the
same table there and set `WEGO_POSTGRES_EXAMPLE_DSN` before running the example.
