package storetest

import (
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestTestDSNKeepsTheSpaceInOptions pins the Postgres URL the store tests
// connect with, because the go job on CI is the only place it used to be
// exercised: url.Values writes the space in the options value as "+", pgx
// percent-decodes the query without reading "+" as a space, and the server
// then refused every connection with SQLSTATE 42704 (unrecognized
// configuration parameter "+synchronous_commit"). Parsing the URL needs no
// server, so the check runs everywhere.
func TestTestDSNKeepsTheSpaceInOptions(t *testing.T) {
	t.Parallel()
	dsn, err := testDSN("postgres://u:p@localhost:5432/db?sslmode=disable", "t_schema")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("pgx rejects %q: %v", dsn, err)
	}
	if got, want := cfg.RuntimeParams["options"], "-c synchronous_commit=off"; got != want {
		t.Fatalf("options = %q, want %q", got, want)
	}
	if got, want := cfg.RuntimeParams["search_path"], "t_schema"; got != want {
		t.Fatalf("search_path = %q, want %q", got, want)
	}
}
