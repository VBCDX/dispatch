package seed

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/store/storetest"
)

// The embedded fixture is decoded by Tables and loaded by Load. Both report
// a demo.json that does not decode, rather than starting an empty database
// that looks like a demo with no data. demoJSON is the embedded bytes, so a
// test replaces it and restores it: nothing is written to the file.

func TestTablesReportsAMalformedFixture(t *testing.T) {
	// Not parallel: every case swaps the package's demoJSON.
	for _, c := range []struct {
		name string
		body string
		want string // the decode error's own words
	}{
		{"not JSON", `{"tables": [`, "unexpected EOF"},
		{"an unknown field", `{"tables": [], "comment": "x"}`, `unknown field "comment"`},
		{"tables of the wrong shape", `{"tables": "orgs"}`, "cannot unmarshal string"},
		{"a row that is not an object", `{"tables": [{"name": "orgs", "rows": [1]}]}`, "cannot unmarshal number"},
	} {
		t.Run(c.name, func(t *testing.T) {
			orig := demoJSON
			t.Cleanup(func() { demoJSON = orig })
			demoJSON = []byte(c.body)

			tables, err := Tables()
			if err == nil {
				t.Fatalf("Tables() = %d tables, nil; want a decode error", len(tables))
			}
			if tables != nil {
				t.Fatalf("Tables() returned %d tables with its error", len(tables))
			}
			if !strings.Contains(err.Error(), "seed: demo.json:") || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to name demo.json and %q", err, c.want)
			}
		})
	}
}

// TestLoadReportsAMalformedFixture: Load hands the decode error to its
// caller before it touches the database, and a fixture the database refuses
// leaves nothing behind: the load is one transaction.
func TestLoadReportsAMalformedFixture(t *testing.T) {
	for _, c := range []struct {
		name string
		body string
		want string
	}{
		{"demo.json does not decode", `{"tables": [`, "seed: demo.json:"},
		{"a table name the loader refuses", `{"tables": [{"name": "Bad Name", "rows": []}]}`, `fixture table name "Bad Name"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			orig := demoJSON
			t.Cleanup(func() { demoJSON = orig })
			demoJSON = []byte(c.body)

			storetest.Run(t, func(t *testing.T, b storetest.Backend) {
				ctx := context.Background()
				st := storetest.Open(t, b)

				n, err := Load(ctx, st, time.Now())
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("Load = %d, %v; want an error naming %q", n, err, c.want)
				}
				if n != 0 {
					t.Fatalf("Load inserted %d rows and then failed", n)
				}
				var orgs int
				if err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM orgs").Scan(&orgs); err != nil {
					t.Fatal(err)
				}
				if orgs != 0 {
					t.Fatalf("%d orgs exist after a failed load, want none: the load is one transaction", orgs)
				}
			})
		})
	}
}
