package postgres

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
)

var errInvalidDSN = errors.New("invalid PostgreSQL DSN")

// pgdriver panics on invalid DSNs and may include credentials in the error.
// Keep recovery limited to connector configuration, before any dialing.
func connector(dsn string) (conn *pgdriver.Connector, err error) {
	defer func() {
		if recover() != nil {
			err = errInvalidDSN
		}
	}()
	return pgdriver.NewConnector(pgdriver.WithDSN(dsn), pgdriver.WithDialTimeout(5*time.Second)), nil
}

// ValidateDSN checks driver options without reading TLS files. Open always
// uses the original DSN, including the certificate and key paths.
func ValidateDSN(dsn string) error {
	u, err := url.Parse(dsn)
	if err != nil {
		return errInvalidDSN
	}
	q := u.Query()
	q.Del("sslrootcert")
	q.Del("sslcert")
	q.Del("sslkey")
	u.RawQuery = q.Encode()
	_, err = connector(u.String())
	return err
}

// Open verifies connectivity before handing the pool to its owner.
func Open(dsn string, hook bun.QueryHook) (*bun.DB, error) {
	conn, err := connector(dsn)
	if err != nil {
		return nil, err
	}
	sqldb := sql.OpenDB(conn)
	sqldb.SetMaxOpenConns(50)
	sqldb.SetMaxIdleConns(25)
	sqldb.SetConnMaxLifetime(30 * time.Minute)
	sqldb.SetConnMaxIdleTime(5 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := sqldb.PingContext(ctx); err != nil {
		return nil, errors.Join(err, sqldb.Close())
	}
	db := bun.NewDB(sqldb, pgdialect.New())
	db.AddQueryHook(hook)
	return db, nil
}
