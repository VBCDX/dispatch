package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/store"
)

// The data layer's own paths: the sidecar list, the fixture loader's value
// shapes and refusals, the archive's three special cases (a listener with no
// caller address, an inline payload, a reply to a root that is gone), the
// audit row's "how" and "who", opening a SQLite URL that carries options,
// and migrations meeting a schema that does not match them.

/* ---------------------------------------------------------------- */
/* Sidecars                                                          */
/* ---------------------------------------------------------------- */

// r2dSidecar inserts a sidecar row straight into the table: nothing in the
// store writes sidecars yet, and ListSidecars is the read that has to work
// when the writer arrives. Timestamps are Unix ms.
func r2dSidecar(t *testing.T, ctx context.Context, st *store.Store, id, agentID, status string, created, seen, revoked int64, version string, previous bool) {
	t.Helper()
	seenCol, revokedCol := "NULL", "NULL"
	if seen > 0 {
		seenCol = strconv.FormatInt(seen, 10)
	}
	if revoked > 0 {
		revokedCol = strconv.FormatInt(revoked, 10)
	}
	versionCol := "NULL"
	if version != "" {
		versionCol = "'" + version + "'"
	}
	prev := "'sha256', 'prev-hash-" + id + "', NULL, 'dsp_sidecar_', 'prev', " + strconv.FormatInt(created-1000, 10) + ", NULL, " +
		strconv.FormatInt(created-500, 10) + ", " + strconv.FormatInt(created-100, 10) + ", NULL, NULL, 0"
	if !previous {
		prev = "NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL"
	}
	q := fmt.Sprintf(`INSERT INTO sidecars (id, org_id, agent_id, name, status,
		    enrollment_enrollment_token_id, enrollment_enrolled_at, enrollment_token_created_by_kind,
		    enrollment_token_created_by_id,
		    credential_current_alg, credential_current_hash, credential_current_prefix, credential_current_last4,
		    credential_current_issued_at,
		    credential_previous_digest_alg, credential_previous_digest_hash, credential_previous_digest_pepper_version,
		    credential_previous_digest_prefix, credential_previous_digest_last4, credential_previous_digest_issued_at,
		    credential_previous_digest_expires_at, credential_previous_grace_until, credential_rotated_at,
		    credential_rotated_by_kind, credential_rotated_by_id, credential_grace_seconds,
		    local, pull_messages_enabled, pull_webhooks_enabled, cache_policy_mode, health_status, health_last_seen_at,
		    health_reported_version, created_at, created_by_kind, created_by_id, updated_at, revoked_at)
		 VALUES ('%s', 'org_acme', '%s', 'sidecar %s', '%s',
		    'et_%s', %d, 'user', 'u_dana',
		    'sha256', 'cur-hash-%s', 'dsp_sidecar_', 'cur1', %d,
		    %s,
		    '{}', TRUE, FALSE, 'off', 'healthy', %s,
		    %s, %d, 'user', 'u_dana', %d, %s)`,
		id, agentID, id, status, id, created, id, created-900, prev, seenCol, versionCol, created, created, revokedCol)
	if _, err := st.DB().ExecContext(ctx, q); err != nil {
		t.Fatalf("inserting sidecar %s: %v", id, err)
	}
}

// TestListSidecars returns each sidecar's own state: the credential in use,
// the one still in its grace window, health, and when it was last seen or
// revoked, newest first and only for the agent asked about.
func TestListSidecars(t *testing.T) {
	t.Parallel()
	seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
		r2dSidecar(t, ctx, st, "sc_old", "ag_planner", "active", 1000, 0, 0, "", false)
		r2dSidecar(t, ctx, st, "sc_new", "ag_planner", "revoked", 2000, 5000, 6000, "1.2.3", true)
		r2dSidecar(t, ctx, st, "sc_other", "ag_builder", "active", 3000, 0, 0, "", false)

		got, err := st.ListSidecars(ctx, "org_acme", "ag_planner")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("ListSidecars = %d rows, want the agent's 2 (not ag_builder's)", len(got))
		}
		if got[0].ID != "sc_new" || got[1].ID != "sc_old" {
			t.Fatalf("ListSidecars order = %s, %s; want newest first", got[0].ID, got[1].ID)
		}

		// The active sidecar: a current credential, no previous one, and
		// nothing that has not happened.
		old := got[1]
		if old.Status != "active" || old.Name != "sidecar sc_old" || old.AgentID != "ag_planner" || old.OrgID != "org_acme" {
			t.Fatalf("sc_old = %+v", old)
		}
		if want := time.UnixMilli(1000).UTC(); !old.CreatedAt.Equal(want) {
			t.Fatalf("sc_old CreatedAt = %v, want %v", old.CreatedAt, want)
		}
		if old.LastSeenAt != nil || old.RevokedAt != nil {
			t.Fatalf("sc_old LastSeenAt/RevokedAt = %v/%v, want nil/nil", old.LastSeenAt, old.RevokedAt)
		}
		if old.Version != "" {
			t.Fatalf("sc_old Version = %q, want empty", old.Version)
		}
		if old.Credential.Current.Last4 != "cur1" || old.Credential.Current.Prefix != "dsp_sidecar_" {
			t.Fatalf("sc_old credential = %+v", old.Credential)
		}
		if old.Credential.Previous != nil || old.Credential.PreviousUntil != nil || old.Credential.RotatedAt != nil {
			t.Fatalf("sc_old credential has a previous one: %+v", old.Credential)
		}

		// The revoked sidecar: still listed, with the previous credential and
		// its grace deadline, and the times it was seen and revoked.
		rev := got[0]
		if rev.Status != "revoked" || rev.Version != "1.2.3" {
			t.Fatalf("sc_new = %+v", rev)
		}
		if rev.LastSeenAt == nil || !rev.LastSeenAt.Equal(time.UnixMilli(5000).UTC()) {
			t.Fatalf("sc_new LastSeenAt = %v, want 5000ms", rev.LastSeenAt)
		}
		if rev.RevokedAt == nil || !rev.RevokedAt.Equal(time.UnixMilli(6000).UTC()) {
			t.Fatalf("sc_new RevokedAt = %v, want 6000ms", rev.RevokedAt)
		}
		cred := rev.Credential
		if cred.Previous == nil || cred.Previous.Last4 != "prev" || cred.Previous.Prefix != "dsp_sidecar_" {
			t.Fatalf("sc_new previous credential = %+v", cred.Previous)
		}
		if cred.PreviousUntil == nil || !cred.PreviousUntil.Equal(time.UnixMilli(1500).UTC()) {
			t.Fatalf("sc_new PreviousUntil = %v, want 1500ms (created-500)", cred.PreviousUntil)
		}
		if cred.RotatedAt == nil || !cred.RotatedAt.Equal(time.UnixMilli(1900).UTC()) {
			t.Fatalf("sc_new RotatedAt = %v, want 1900ms (created-100)", cred.RotatedAt)
		}

		// An agent with no sidecar is an empty list, not an error.
		none, err := st.ListSidecars(ctx, "org_acme", "ag_reviewer")
		if err != nil || len(none) != 0 {
			t.Fatalf("ListSidecars(none) = %v, %v; want empty, nil", none, err)
		}
	})
}

// TestListSidecarsReportsAReadFault: a sidecar row the scan cannot fill is
// an error, not a shorter list.
func TestListSidecarsReportsAReadFault(t *testing.T) {
	t.Parallel()
	seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
		r2dSidecar(t, ctx, st, "sc_old", "ag_planner", "active", 1000, 0, 0, "", false)
		if _, err := st.ListSidecars(ctx, "org_acme", "ag_planner"); err != nil {
			t.Fatalf("control, no fault: %v", err)
		}
		// health_status is named only by this SELECT: nothing earlier reads it.
		r2b4Exec(t, ctx, st, "ALTER TABLE sidecars RENAME COLUMN health_status TO health_status_gone")
		if _, err := st.ListSidecars(ctx, "org_acme", "ag_planner"); err == nil || !strings.Contains(err.Error(), "health_status") {
			t.Fatalf("ListSidecars = %v, want the scan's own error", err)
		}
	})
}

/* ---------------------------------------------------------------- */
/* Fixtures                                                          */
/* ---------------------------------------------------------------- */

// r2dFixtureTable makes a table with the three shapes a fixture value can
// have: a whole number, a fraction, and JSON. The JSON column is declared the
// way the migrations declare theirs: jsonb on Postgres, TEXT on SQLite, where
// migrate.go rewrites jsonb. On SQLite a whole number lands in TEXT as it is;
// on Postgres the column has to be jsonb, because a JSON number is encoded for
// the column's own type and an int64 has no plan for a text parameter.
func r2dFixtureTable(t *testing.T, ctx context.Context, st *store.Store) {
	t.Helper()
	doc := "TEXT"
	if st.Dialect() == store.Postgres {
		doc = "jsonb"
	}
	if _, err := st.DB().ExecContext(ctx,
		`CREATE TABLE r2fixture (id TEXT PRIMARY KEY, ratio DOUBLE PRECISION, doc `+doc+`)`); err != nil {
		t.Fatalf("creating the fixture table: %v", err)
	}
}

// TestLoadFixtureValueShapes: a JSON number that is whole is stored as an
// integer, a fraction stays a float, and an object is JSON text unless it is
// exactly an instant.
func TestLoadFixtureValueShapes(t *testing.T) {
	t.Parallel()
	seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
		r2dFixtureTable(t, ctx, st)
		now := seedNow
		tables := []store.FixtureTable{{Name: "r2fixture", Rows: []map[string]any{
			{"id": "half", "ratio": 1.5, "doc": map[string]any{"$t": "soon"}},
			{"id": "instant", "ratio": 2.0, "doc": map[string]any{"$t": float64(1500)}},
			{"id": "nested", "ratio": 3.0, "doc": []any{map[string]any{"$t": float64(-1000)}, "x"}},
		}}}
		n, err := st.LoadFixture(ctx, tables, now)
		if err != nil || n != 3 {
			t.Fatalf("LoadFixture = %d, %v; want 3, nil", n, err)
		}

		scan := func(id string) (float64, string) {
			t.Helper()
			var ratio float64
			var doc string
			if err := st.DB().QueryRowContext(ctx, "SELECT ratio, doc FROM r2fixture WHERE id = '"+id+"'").Scan(&ratio, &doc); err != nil {
				t.Fatalf("%s: %v", id, err)
			}
			return ratio, doc
		}

		if ratio, _ := scan("half"); ratio != 1.5 {
			t.Fatalf("ratio = %v, want the fraction 1.5 kept", ratio)
		}
		// {"$t": "soon"} is not an instant: it is stored as the JSON it is,
		// not turned into a number.
		if _, doc := scan("half"); !strings.Contains(doc, `"$t"`) || !strings.Contains(doc, "soon") {
			t.Fatalf("doc = %s, want the object stored as JSON text", doc)
		}
		if ratio, _ := scan("instant"); ratio != 2 {
			t.Fatalf("ratio = %v, want the whole number 2", ratio)
		}
		// {"$t": 1500} is an instant: load time + 1500 ms, as an integer.
		if _, doc := scan("instant"); doc != strconv.FormatInt(now.Add(1500*time.Millisecond).UnixMilli(), 10) {
			t.Fatalf("doc = %s, want the instant %d", doc, now.Add(1500*time.Millisecond).UnixMilli())
		}
		// An instant inside an array is resolved too.
		if _, doc := scan("nested"); !strings.Contains(doc, strconv.FormatInt(now.Add(-time.Second).UnixMilli(), 10)) || !strings.Contains(doc, `"x"`) {
			t.Fatalf("doc = %s, want the array with %d inside", doc, now.Add(-time.Second).UnixMilli())
		}

		// Loading the same fixture again inserts nothing: rows are never
		// updated, so the second load is a no-op even with a later now.
		again, err := st.LoadFixture(ctx, tables, now.Add(time.Hour))
		if err != nil || again != 0 {
			t.Fatalf("second LoadFixture = %d, %v; want 0, nil", again, err)
		}
	})
}

// TestLoadFixtureRefusesNames: a table or column name from a fixture goes
// into the statement as an identifier, so anything that is not one is
// refused before the transaction writes.
func TestLoadFixtureRefusesNames(t *testing.T) {
	t.Parallel()
	seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
		r2dFixtureTable(t, ctx, st)
		for _, c := range []struct {
			name string
			in   store.FixtureTable
			want string
		}{
			{"a table name that is not an identifier",
				store.FixtureTable{Name: "r2fixture; DROP TABLE users", Rows: []map[string]any{{"id": "x"}}},
				"fixture table name"},
			{"a column name that is not an identifier",
				store.FixtureTable{Name: "r2fixture", Rows: []map[string]any{{"id or 1=1": "x"}}},
				"column name"},
		} {
			t.Run(c.name, func(t *testing.T) {
				n, err := st.LoadFixture(ctx, []store.FixtureTable{c.in}, seedNow)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("LoadFixture = %d, %v; want an error naming the %s", n, err, c.want)
				}
				var rows int
				if err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM r2fixture").Scan(&rows); err != nil {
					t.Fatal(err)
				}
				if rows != 0 {
					t.Fatalf("%d rows were written by a refused fixture", rows)
				}
			})
		}
	})
}

/* ---------------------------------------------------------------- */
/* Archive                                                           */
/* ---------------------------------------------------------------- */

// TestArchiveMessageSpecialCases: three messages the archiver has to store
// as they are: a listener whose call carried no address, one with a payload,
// and a reply whose root has already been pruned.
func TestArchiveMessageSpecialCases(t *testing.T) {
	t.Parallel()
	t.Run("a listener with no caller address is stored as unknown", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			ok, err := st.ArchiveMessage(ctx, store.ArchivedMessage{
				ID: "msg_r2_listener", OrgID: "org_acme", WorkspaceID: "ws_rel",
				AuthorKind: "listener", AuthorID: "lsn_r2", Body: "called in",
				CreatedAt: seedNow, Trk: "trk_r2l", StreamSeq: 1,
			})
			if err != nil || !ok {
				t.Fatalf("ArchiveMessage = %v, %v", ok, err)
			}
			var from string
			if err := st.DB().QueryRowContext(ctx,
				"SELECT author_from FROM messages WHERE id = 'msg_r2_listener'").Scan(&from); err != nil {
				t.Fatal(err)
			}
			if from != "unknown" {
				t.Fatalf("author_from = %q, want \"unknown\": the schema requires an address", from)
			}
		})
	})

	t.Run("a payload is stored inline", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			payload := json.RawMessage(`{"blocks":[{"type":"text"}]}`)
			ok, err := st.ArchiveMessage(ctx, store.ArchivedMessage{
				ID: "msg_r2_payload", OrgID: "org_acme", WorkspaceID: "ws_rel",
				AuthorKind: "agent", AuthorID: "ag_planner", Body: "with a payload",
				Payload: payload, CreatedAt: seedNow, Trk: "trk_r2p", StreamSeq: 2,
			})
			if err != nil || !ok {
				t.Fatalf("ArchiveMessage = %v, %v", ok, err)
			}
			var storage, stored string
			if err := st.DB().QueryRowContext(ctx,
				"SELECT payload_storage, payload_json FROM messages WHERE id = 'msg_r2_payload'").Scan(&storage, &stored); err != nil {
				t.Fatal(err)
			}
			if storage != "inline" {
				t.Fatalf("payload_storage = %q, want inline", storage)
			}
			if !strings.Contains(stored, `"blocks"`) {
				t.Fatalf("payload_json = %s, want the payload", stored)
			}
		})
	})

	t.Run("a reply to a pruned root stays a plain message", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			ok, err := st.ArchiveMessage(ctx, store.ArchivedMessage{
				ID: "msg_r2_orphan", OrgID: "org_acme", WorkspaceID: "ws_rel",
				AuthorKind: "user", AuthorID: "u_mia", Body: "reply to nothing",
				ThreadRootID: "msg_gone", CreatedAt: seedNow, Trk: "trk_r2o", StreamSeq: 3,
			})
			if err != nil || !ok {
				t.Fatalf("ArchiveMessage = %v, %v", ok, err)
			}
			var root string
			if err := st.DB().QueryRowContext(ctx,
				"SELECT thread_root_id FROM messages WHERE id = 'msg_r2_orphan'").Scan(&root); err != nil {
				t.Fatal(err)
			}
			if root != "msg_gone" {
				t.Fatalf("thread_root_id = %q, want the id recorded", root)
			}
			var threads int
			if err := st.DB().QueryRowContext(ctx,
				"SELECT COUNT(*) FROM threads WHERE id = 'msg_gone'").Scan(&threads); err != nil {
				t.Fatal(err)
			}
			if threads != 0 {
				t.Fatalf("a thread row was created for a root that does not exist")
			}
		})
	})
}

/* ---------------------------------------------------------------- */
/* Audit: how and who                                                */
/* ---------------------------------------------------------------- */

// TestAuditRecordsTheChannelAndThePerson: an audit row records the channel
// the actor used, and a person with no display name reads as their email in
// the audit text rather than as nothing.
func TestAuditRecordsTheChannelAndThePerson(t *testing.T) {
	t.Parallel()
	seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
		// A person with no display name: the audit text must fall back to
		// the email.
		r2b4Exec(t, ctx, st, "UPDATE users SET name = '' WHERE id = 'u_sam'")

		by := store.Actor{Kind: "user", ID: "u_dana", Label: "Dana Keller",
			Via: &store.ActorVia{Kind: "api_console", ID: "tk_r2", Label: "API console"}}
		ws, err := st.CreateWorkspace(ctx, "org_acme", by, store.WorkspaceInput{Name: "r2 audit"}, seedNow)
		if err != nil {
			t.Fatal(err)
		}

		var viaKind, viaID, viaLabel string
		if err := st.DB().QueryRowContext(ctx,
			`SELECT actor_via_kind, actor_via_id, actor_via_label FROM audit_events
			  WHERE workspace_id = '`+ws.ID+`' AND shared = TRUE`).Scan(&viaKind, &viaID, &viaLabel); err != nil {
			t.Fatal(err)
		}
		if viaKind != "api_console" || viaID != "tk_r2" || viaLabel != "API console" {
			t.Fatalf("actor_via = %s/%s/%s, want the channel the actor used", viaKind, viaID, viaLabel)
		}

		// Adding the person with no display name: the audit row's subject
		// label is their email, because a blank name is not a label.
		if _, err := st.AddWorkspaceMember(ctx, "org_acme", "ws_rel", by,
			store.MemberInput{Kind: "user", ID: "u_sam", Role: store.WSRoleMember, Read: true}, seedNow); err != nil {
			t.Fatal(err)
		}
		var subjectLabel, object string
		if err := st.DB().QueryRowContext(ctx,
			`SELECT subject_label, object FROM audit_events
			  WHERE workspace_id = 'ws_rel' AND subject_kind = 'user' AND subject_id = 'u_sam'
			  ORDER BY at DESC, id DESC`).Scan(&subjectLabel, &object); err != nil {
			t.Fatal(err)
		}
		if subjectLabel != "sam@acme.com" {
			t.Fatalf("subject_label = %q, want the email when the name is empty", subjectLabel)
		}
		if !strings.Contains(object, "sam@acme.com") {
			t.Fatalf("audit object = %q, want the email in the text", object)
		}
	})
}

// TestWorkspaceAccessNeverGivesWriteWithoutRead: a membership with write
// but not read is refused by the schema, so the store never has to describe
// one; turning read off turns write off with it, and the audit says how the
// access changed.
func TestWorkspaceAccessNeverGivesWriteWithoutRead(t *testing.T) {
	t.Parallel()
	seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
		r2b4Exec(t, ctx, st, "UPDATE membership_access SET read = TRUE, write = TRUE WHERE id = 'wm_rel_planner'")

		// The database itself refuses write without read: this is why
		// accessLabel has no "write" description to give.
		if _, err := st.DB().ExecContext(ctx,
			"UPDATE membership_access SET read = FALSE WHERE id = 'wm_rel_planner'"); err == nil {
			t.Fatal("the schema accepted write without read")
		}

		// The store's own path keeps the invariant: read off takes write
		// with it, and the audit row describes the result.
		m, err := st.UpdateWorkspaceMember(ctx, "org_acme", "ws_rel", "wm_rel_planner", r2b4By,
			store.MemberPatch{Read: r2b1Ptr(false)}, seedNow)
		if err != nil {
			t.Fatal(err)
		}
		if m.Read || m.Write {
			t.Fatalf("Read = %v, Write = %v; turning read off must turn write off", m.Read, m.Write)
		}
		var object string
		if err := st.DB().QueryRowContext(ctx,
			`SELECT object FROM audit_events WHERE workspace_id = 'ws_rel' AND subject_id = 'ag_planner'
			  ORDER BY at DESC, id DESC`).Scan(&object); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(object, "→ none") {
			t.Fatalf("audit object = %q, want the access described as none", object)
		}

		// And write on brings read with it.
		m, err = st.UpdateWorkspaceMember(ctx, "org_acme", "ws_rel", "wm_rel_planner", r2b4By,
			store.MemberPatch{Write: r2b1Ptr(true)}, seedNow)
		if err != nil {
			t.Fatal(err)
		}
		if !m.Read || !m.Write {
			t.Fatalf("Read = %v, Write = %v; turning write on must turn read on", m.Read, m.Write)
		}
	})
}

/* ---------------------------------------------------------------- */
/* Opening a SQLite URL that carries options                         */
/* ---------------------------------------------------------------- */

// TestOpenSQLiteURLOptions: the documented sqlite URL may carry a query
// string; the file path is what precedes it.
func TestOpenSQLiteURLOptions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "dispatch.db")
	st, err := store.Open(ctx, "sqlite://"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("Open with URL options: %v", err)
	}
	defer st.Close()
	if st.Dialect() != store.SQLite {
		t.Fatalf("Dialect = %v, want SQLite", st.Dialect())
	}
	// The migrations ran on the file the path names, not on a file called
	// "dispatch.db?_pragma=...".
	if n, err := st.CountUsers(ctx); err != nil || n != 0 {
		t.Fatalf("CountUsers = %d, %v; want 0, nil", n, err)
	}
	if !fileExists(path) {
		t.Fatalf("no database file at %s", path)
	}
}

/* ---------------------------------------------------------------- */
/* Migrations against a schema that does not match                  */
/* ---------------------------------------------------------------- */

// TestMigrateReportsAnIncompatibleSchema: a database whose bookkeeping table
// is not the one the migrations wrote is reported, not silently migrated
// over, because the alternative is a half-applied schema nobody can see.
func TestMigrateReportsAnIncompatibleSchema(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// tamper runs against a store migrated to version 0: the file and
		// the schema_migrations table exist, nothing else does.
		tamper []string
		want   string
	}{
		{"the version column is not where it was",
			[]string{"ALTER TABLE schema_migrations RENAME COLUMN version TO version_gone"},
			"version"},
		{"a version that is not a number",
			[]string{
				"DROP TABLE schema_migrations",
				"CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at BIGINT NOT NULL)",
				"INSERT INTO schema_migrations (version, applied_at) VALUES ('not-a-number', 1)",
			},
			"not-a-number"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			url := "sqlite://" + filepath.Join(t.TempDir(), "dispatch.db")
			st, err := store.OpenAt(ctx, url, 0)
			if err != nil {
				t.Fatalf("OpenAt(0): %v", err)
			}
			for _, q := range c.tamper {
				if _, err := st.DB().ExecContext(ctx, q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			_, err = store.Open(ctx, url)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Open = %v, want the migration to report %q", err, c.want)
			}
			if errors.Is(err, store.ErrNotFound) {
				t.Fatalf("Open = ErrNotFound, want a migration error")
			}
		})
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

/* ---------------------------------------------------------------- */
/* The admin writes: a statement in the middle of one fails          */
/* ---------------------------------------------------------------- */

// r2dCount runs a count query.
func r2dCount(t *testing.T, ctx context.Context, st *store.Store, q string) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRowContext(ctx, q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// TestAdminWritesReportAFailingStatement: each admin write runs several
// statements in one transaction. A statement that fails is reported and the
// transaction rolls back, so the change it was making is not half-applied.
// The fault is a rename of the one table or column that statement alone
// reads, so the call stops there and nowhere earlier; the driver names the
// identifier it cannot find, which is the proof the fault fired.
func TestAdminWritesReportAFailingStatement(t *testing.T) {
	t.Parallel()
	suspendMia := []string{
		`INSERT INTO suspensions (id, org_id, user_id, membership_id, status, suspended_at,
		    suspended_by_kind, suspended_by_id, reason, previous_status)
		 VALUES ('susp_r2', 'org_acme', 'u_mia', 'om_acme_mia', 'active', 1, 'user', 'u_dana', NULL, 'active')`,
		`UPDATE org_memberships SET status = 'suspended', suspended_from = 'active', suspension_id = 'susp_r2'
		  WHERE id = 'om_acme_mia'`,
	}
	invite := func(ctx context.Context, st *store.Store) error {
		_, err := st.InviteToOrg(ctx, "org_acme", "new.person@acme.com", store.RoleUser,
			store.IssuedToken{Hash: "r2-inv-hash", Prefix: store.InvitationTokenPrefix, Last4: "r2ab"},
			r2b4By, seedNow)
		return err
	}
	member := func(wsID, id string, p store.MemberPatch) func(context.Context, *store.Store) error {
		return func(ctx context.Context, st *store.Store) error {
			_, err := st.UpdateWorkspaceMember(ctx, "org_acme", wsID, id, r2b4By, p, seedNow)
			return err
		}
	}
	remove := func(ctx context.Context, st *store.Store) error {
		_, err := st.RemoveWorkspaceMember(ctx, "org_acme", "ws_rel", "wm_rel_mia", r2b4By, seedNow)
		return err
	}
	block := func(blocked bool) func(context.Context, *store.Store) error {
		return func(ctx context.Context, st *store.Store) error {
			_, err := st.SetWorkspaceBlock(ctx, "org_acme", "ws_rel", "ag_planner", blocked, r2b4By, seedNow)
			return err
		}
	}
	suspend := func(ctx context.Context, st *store.Store) error {
		_, err := st.SuspendOrgMember(ctx, "org_acme", "u_mia", "r2", r2b4By, seedNow)
		return err
	}
	resume := func(ctx context.Context, st *store.Store) error {
		_, err := st.ResumeOrgMember(ctx, "org_acme", "u_mia", r2b4By, seedNow)
		return err
	}
	removeOrg := func(ctx context.Context, st *store.Store) error {
		return st.RemoveOrgMember(ctx, "org_acme", "u_mia", r2b4By, seedNow)
	}

	for _, c := range []struct {
		name  string
		setup []string
		fault string
		call  func(context.Context, *store.Store) error
		// want is the identifier the broken statement names, which the
		// driver's error must mention: it is what proves the fault fired.
		want string
		// probe is a count the failed transaction must leave as it was.
		probe string
	}{
		// UpdateWorkspaceMember
		{"UpdateWorkspaceMember: the workspace read fails (write.go:719-720)",
			nil, "ALTER TABLE workspaces RENAME COLUMN name TO name_gone",
			member("ws_rel", "wm_rel_mia", store.MemberPatch{Read: r2b1Ptr(true)}), "name", "SELECT COUNT(*) FROM audit_events"},
		{"UpdateWorkspaceMember: the membership read fails (write.go:723-724)",
			nil, "ALTER TABLE workspace_memberships RENAME COLUMN added_at TO added_at_gone",
			member("ws_rel", "wm_rel_mia", store.MemberPatch{Read: r2b1Ptr(true)}), "added_at", "SELECT COUNT(*) FROM audit_events"},
		{"UpdateWorkspaceMember: demoting the last explicit admin fails on the lookup (write.go:733-735)",
			nil, "ALTER TABLE org_memberships RENAME COLUMN status TO status_gone",
			member("ws_rel", "wm_rel_ravi", store.MemberPatch{Role: r2b1Ptr(store.WSRoleMember)}), "status", "SELECT COUNT(*) FROM workspace_memberships WHERE role = 'workspace_admin'"},
		{"UpdateWorkspaceMember: the role audit fails (write.go:761-766)",
			nil, "ALTER TABLE audit_events RENAME TO audit_events_gone",
			member("ws_rel", "wm_rel_builder", store.MemberPatch{Role: r2b1Ptr(store.WSRoleAdmin)}), "audit_events", "SELECT COUNT(*) FROM membership_access WHERE agent_role = 'workspace_admin'"},
		{"UpdateWorkspaceMember: the default-admin audit fails (write.go:767-769)",
			nil, "ALTER TABLE org_memberships RENAME COLUMN role TO role_gone",
			// ws_sbx's only human admin: demoting them falls back to the
			// org's default admins, whose role this audit reads. Not
			// users.email: principalLabel reads that earlier and swallows
			// the error, so on Postgres that first failed statement aborts
			// the transaction and the next one answers 25P02 instead of
			// naming the identifier this row renamed.
			member("ws_sbx", "wm_sbx_ravi", store.MemberPatch{Role: r2b1Ptr(store.WSRoleMember)}), "om.role", "SELECT COUNT(*) FROM workspace_memberships WHERE role = 'workspace_admin'"},
		{"UpdateWorkspaceMember: the access update fails (write.go:790-795)",
			nil, "ALTER TABLE membership_access RENAME COLUMN updated_by_label TO updated_by_label_gone",
			member("ws_rel", "wm_rel_mia", store.MemberPatch{Read: r2b1Ptr(false)}), "updated_by_label", "SELECT COUNT(*) FROM audit_events"},
		{"UpdateWorkspaceMember: the access insert for a user added outside Dispatch fails (write.go:800-805)",
			[]string{"DELETE FROM membership_access WHERE id = 'wm_rel_mia'"},
			"ALTER TABLE membership_access RENAME COLUMN member_kind TO member_kind_gone",
			member("ws_rel", "wm_rel_mia", store.MemberPatch{Read: r2b1Ptr(false)}), "member_kind", "SELECT COUNT(*) FROM membership_access WHERE id = 'wm_rel_mia'"},

		// RemoveWorkspaceMember
		{"RemoveWorkspaceMember: the workspace read fails (write.go:831-832)",
			nil, "ALTER TABLE workspaces RENAME COLUMN name TO name_gone",
			remove, "name", "SELECT COUNT(*) FROM workspace_memberships WHERE id = 'wm_rel_mia'"},
		{"RemoveWorkspaceMember: the membership read fails (write.go:834-835)",
			nil, "ALTER TABLE workspace_memberships RENAME COLUMN added_at TO added_at_gone",
			remove, "added_at", "SELECT COUNT(*) FROM workspace_memberships WHERE id = 'wm_rel_mia'"},
		{"RemoveWorkspaceMember: the sole-admin lookup fails (write.go:840-842)",
			nil, "ALTER TABLE org_memberships RENAME COLUMN status TO status_gone",
			remove, "status", "SELECT COUNT(*) FROM workspace_memberships WHERE id = 'wm_rel_mia'"},
		{"RemoveWorkspaceMember: the audit fails (write.go:852-860)",
			nil, "ALTER TABLE audit_events RENAME TO audit_events_gone",
			remove, "audit_events", "SELECT COUNT(*) FROM workspace_memberships WHERE id = 'wm_rel_mia'"},

		// SetWorkspaceBlock
		{"SetWorkspaceBlock: the workspace read fails (write.go:971-973)",
			nil, "ALTER TABLE workspaces RENAME COLUMN name TO name_gone",
			block(true), "name", "SELECT COUNT(*) FROM workspace_settings_agent_blocklist"},
		{"SetWorkspaceBlock: the agent lookup fails (write.go:977-983)",
			nil, "ALTER TABLE agents RENAME COLUMN id TO id_gone",
			block(true), "id", "SELECT COUNT(*) FROM workspace_settings_agent_blocklist"},
		{"SetWorkspaceBlock: the insert fails (write.go:987-991)",
			nil, "ALTER TABLE workspace_settings_agent_blocklist RENAME COLUMN workspace_id TO workspace_id_gone",
			block(true), "workspace_id", "SELECT COUNT(*) FROM workspace_settings_agent_blocklist"},
		{"SetWorkspaceBlock: the delete fails (write.go:993-997)",
			nil, "ALTER TABLE workspace_settings_agent_blocklist RENAME COLUMN agent_id TO agent_id_gone",
			block(false), "agent_id", "SELECT COUNT(*) FROM workspace_settings_agent_blocklist"},

		// InviteToOrg
		{"InviteToOrg: the address-already-in-the-org query fails (write.go:1090-1093)",
			nil, "ALTER TABLE users RENAME COLUMN email_lower TO email_lower_gone",
			invite, "email_lower", "SELECT COUNT(*) FROM users"},
		{"InviteToOrg: the user insert fails (write.go:1101-1104)",
			nil, "ALTER TABLE users RENAME COLUMN name TO name_gone",
			invite, "name", "SELECT COUNT(*) FROM users"},
		{"InviteToOrg: the invitation insert fails (write.go:1107-1114)",
			nil, "ALTER TABLE invitations RENAME COLUMN token_prefix TO token_prefix_gone",
			invite, "token_prefix", "SELECT COUNT(*) FROM users"},
		{"InviteToOrg: the org membership insert fails (write.go:1115-1120)",
			nil, "ALTER TABLE org_memberships RENAME COLUMN invitation_id TO invitation_id_gone",
			invite, "invitation_id", "SELECT COUNT(*) FROM users"},
		{"InviteToOrg: the audit fails (write.go:1121-1129)",
			nil, "ALTER TABLE audit_events RENAME TO audit_events_gone",
			invite, "audit_events", "SELECT COUNT(*) FROM users"},

		// SuspendOrgMember
		{"SuspendOrgMember: the org membership read fails (write.go:1194-1197)",
			nil, "ALTER TABLE users RENAME COLUMN email TO email_gone",
			suspend, "email", "SELECT COUNT(*) FROM suspensions"},
		{"SuspendOrgMember: the default-admin lookup fails (write.go:1206-1209)",
			nil, "ALTER TABLE workspaces RENAME COLUMN status TO status_gone",
			suspend, "status", "SELECT COUNT(*) FROM suspensions"},
		{"SuspendOrgMember: the suspension insert fails (write.go:1212-1216)",
			nil, "ALTER TABLE suspensions RENAME COLUMN previous_status TO previous_status_gone",
			suspend, "previous_status", "SELECT COUNT(*) FROM org_memberships WHERE status = 'suspended'"},
		{"SuspendOrgMember: the membership update fails (write.go:1217-1221)",
			nil, "ALTER TABLE org_memberships RENAME COLUMN updated_at TO updated_at_gone",
			suspend, "updated_at", "SELECT COUNT(*) FROM suspensions"},

		// ResumeOrgMember
		{"ResumeOrgMember: the org membership read fails (write.go:1248-1251)",
			suspendMia, "ALTER TABLE users RENAME COLUMN email TO email_gone",
			resume, "email", "SELECT COUNT(*) FROM suspensions WHERE status = 'active'"},
		{"ResumeOrgMember: the suspension update fails (write.go:1260-1263)",
			suspendMia, "ALTER TABLE suspensions RENAME COLUMN resumed_at TO resumed_at_gone",
			resume, "resumed_at", "SELECT COUNT(*) FROM org_memberships WHERE status = 'suspended'"},
		{"ResumeOrgMember: the membership update fails (write.go:1264-1268)",
			suspendMia, "ALTER TABLE org_memberships RENAME COLUMN rev TO rev_gone",
			resume, "rev", "SELECT COUNT(*) FROM suspensions WHERE status = 'active'"},

		// RemoveOrgMember
		{"RemoveOrgMember: the org membership read fails (write.go:1296-1299)",
			nil, "ALTER TABLE users RENAME COLUMN email TO email_gone",
			removeOrg, "email", "SELECT COUNT(*) FROM org_memberships WHERE user_id = 'u_mia'"},
		{"RemoveOrgMember: the default-admin lookup fails (write.go:1305-1308)",
			nil, "ALTER TABLE workspaces RENAME COLUMN status TO status_gone",
			removeOrg, "status", "SELECT COUNT(*) FROM org_memberships WHERE user_id = 'u_mia'"},
		{"RemoveOrgMember: the workspace membership query fails (write.go:1310-1313)",
			nil, "ALTER TABLE workspace_memberships RENAME COLUMN id TO id_gone",
			removeOrg, "id", "SELECT COUNT(*) FROM audit_events"},
		{"RemoveOrgMember: the invitation revoke fails (write.go:1332-1336)",
			nil, "ALTER TABLE invitations RENAME COLUMN revoked_at TO revoked_at_gone",
			removeOrg, "revoked_at", "SELECT COUNT(*) FROM org_memberships WHERE user_id = 'u_mia'"},
		{"RemoveOrgMember: the suspension update fails (write.go:1337-1340)",
			nil, "ALTER TABLE suspensions RENAME COLUMN resumed_at TO resumed_at_gone",
			removeOrg, "resumed_at", "SELECT COUNT(*) FROM org_memberships WHERE user_id = 'u_mia'"},
		{"RemoveOrgMember: the audit fails (write.go:1344-1352)",
			nil, "ALTER TABLE audit_events RENAME TO audit_events_gone",
			removeOrg, "audit_events", "SELECT COUNT(*) FROM org_memberships WHERE user_id = 'u_mia'"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
				for _, q := range c.setup {
					if _, err := st.DB().ExecContext(ctx, q); err != nil {
						t.Fatalf("setup %s: %v", q, err)
					}
				}
				before := r2dCount(t, ctx, st, c.probe)
				r2b4Exec(t, ctx, st, c.fault)

				err := c.call(ctx, st)
				if err == nil {
					t.Fatalf("no error: the fault %q did not reach the statement", c.fault)
				}
				if !strings.Contains(err.Error(), c.want) {
					t.Fatalf("err = %v, want it to name %q: the call stopped somewhere else", err, c.want)
				}
				if errors.Is(err, store.ErrNotFound) {
					t.Fatalf("err = %v, want the statement's own error, not ErrNotFound", err)
				}
				if after := r2dCount(t, ctx, st, c.probe); after != before {
					t.Fatalf("%s: %d -> %d: the failed write left a change", c.probe, before, after)
				}
			})
		})
	}
}

// TestUpdateWorkspaceMemberAddsAnAccessRowForAUser: a user whose membership
// was created outside Dispatch has no access row. Changing their access
// creates it rather than reporting that nothing matched.
func TestUpdateWorkspaceMemberAddsAnAccessRowForAUser(t *testing.T) {
	t.Parallel()
	seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
		r2b4Exec(t, ctx, st, "DELETE FROM membership_access WHERE id = 'wm_rel_mia'")
		// Without an access row a human reads and writes by default, so
		// turning read off is a change the write has to record.
		m, err := st.UpdateWorkspaceMember(ctx, "org_acme", "ws_rel", "wm_rel_mia", r2b4By,
			store.MemberPatch{Read: r2b1Ptr(false)}, seedNow)
		if err != nil {
			t.Fatal(err)
		}
		// A human always reads, so the row records read without write.
		if !m.Read || m.Write {
			t.Fatalf("Read = %v, Write = %v; want the created row to be read-only", m.Read, m.Write)
		}
		if n := r2dCount(t, ctx, st, "SELECT COUNT(*) FROM membership_access WHERE id = 'wm_rel_mia'"); n != 1 {
			t.Fatalf("membership_access rows = %d, want the row the write created", n)
		}
	})
}

// TestSetWorkspaceBlockDoesNothingWhenNothingChanges: blocking an agent that
// is blocked already, and unblocking one that is not, write nothing.
func TestSetWorkspaceBlockDoesNothingWhenNothingChanges(t *testing.T) {
	t.Parallel()
	seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
		audits := r2b1Audits(t, ctx, st)
		// ag_scraper is on ws_rel's blocklist in the demo data.
		changed, err := st.SetWorkspaceBlock(ctx, "org_acme", "ws_rel", "ag_scraper", true, r2b4By, seedNow)
		if err != nil || changed {
			t.Fatalf("blocking a blocked agent = %v, %v; want false, nil", changed, err)
		}
		changed, err = st.SetWorkspaceBlock(ctx, "org_acme", "ws_rel", "ag_planner", false, r2b4By, seedNow)
		if err != nil || changed {
			t.Fatalf("unblocking an unblocked agent = %v, %v; want false, nil", changed, err)
		}
		if after := r2b1Audits(t, ctx, st); after != audits {
			t.Fatalf("audit rows %d -> %d: a no-op block was audited", audits, after)
		}
	})
}
