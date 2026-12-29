package postgres

import "testing"

func TestOpenRejectsUnreachableServer(t *testing.T) {
	db, err := Open("postgres://user@127.0.0.1:0/test?sslmode=disable", nil)
	if db != nil {
		db.Close()
		t.Fatal("returned a database after a failed ping")
	}
	if err == nil {
		t.Fatal("missing connection error")
	}
}

func TestValidateDSNDefersCertificateLoading(t *testing.T) {
	dsn := "postgres://user@localhost/test?sslmode=verify-full&sslrootcert=" + t.TempDir() + "/missing.crt"
	if err := ValidateDSN(dsn); err != nil {
		t.Fatal(err)
	}
	if _, err := connector(dsn); err == nil {
		t.Fatal("connector ignored missing root certificate")
	}
}
