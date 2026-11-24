package store_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/seed"
	"github.com/VBCDX/dispatch/internal/store"
	"github.com/VBCDX/dispatch/internal/store/storetest"
)

// r2b4Seeded is seeded with the backend's name, for the faults whose SQL
// differs: a Postgres column must change type before it can hold a value
// of the wrong kind.
func r2b4Seeded(t *testing.T, fn func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend)) {
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		ctx := context.Background()
		st := storetest.Open(t, b)
		if _, err := seed.Load(ctx, st, seedNow); err != nil {
			t.Fatal(err)
		}
		fn(t, ctx, st, b)
	})
}

func r2b4Exec(t *testing.T, ctx context.Context, st *store.Store, stmts ...string) {
	t.Helper()
	for _, q := range stmts {
		if _, err := st.DB().ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// r2b4Wrong stores value in table.col for the rows matching where; on
// Postgres the column becomes text first so it can hold it.
func r2b4Wrong(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend, table, col, where, value string) {
	t.Helper()
	if b.Name == "postgres" {
		r2b4Exec(t, ctx, st, "ALTER TABLE "+table+" ALTER COLUMN "+col+" TYPE text USING "+col+"::text")
	}
	r2b4Exec(t, ctx, st, "UPDATE "+table+" SET "+col+" = '"+value+"' WHERE "+where)
}

func r2b4Count(t *testing.T, ctx context.Context, st *store.Store, query string) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRowContext(ctx, query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// r2b4Org adds an org with no workspaces, agents or settings row.
const r2b4Org = `INSERT INTO orgs (id, name, status, audit_retention_days, created_at, created_by_kind, created_by_id, updated_at, rev)
	VALUES ('org_r2b4', 'Empty Org', 'active', 30, 1, 'user', 'u_dana', 1, 0)`

// r2b4Audit inserts one audit event; ws and via are SQL literals (NULL or a quoted value).
func r2b4Audit(id, ws string, at int64, via string) string {
	viaCols := "NULL, NULL, NULL"
	if via != "NULL" {
		viaCols = via
	}
	return `INSERT INTO audit_events (id, org_id, workspace_id, app, shared, type, severity, at, actor_kind, actor_id, actor_label,
		actor_via_kind, actor_via_id, actor_via_label, object, result, trk, expire_at)
		VALUES ('` + id + `', 'org_acme', ` + ws + `, 'dispatch', FALSE, 'admin', 'info', ` + r2b4Itoa(at) + `, 'user', 'u_dana', 'Dana Keller', ` +
		viaCols + `, 'r2b4 object', 'ok', 'trk_` + id + `', 9999999999999)`
}

func r2b4Itoa(n int64) string { return strconv.FormatInt(n, 10) }

var r2b4By = store.Actor{Kind: "user", ID: "u_dana", Label: "Dana Keller"}

// TestR2B4ReadFaults: every read fails, and says so, when the row it reads
// can't be read or the table it reads from is gone.
func TestR2B4ReadFaults(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name string
		prep func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend)
		call func(ctx context.Context, st *store.Store) error
		want string // a substring of the error; "" = any error that isn't ErrNotFound
	}{
		{"ListUserSessions: a session row can't be read (read.go:261)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Wrong(t, ctx, st, b, "sessions", "created_at", "user_id = 'u_dana'", "not-a-number")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.ListUserSessions(ctx, "u_dana", seedNow)
				return err
			}, ""},
		{"ListWorkspaces: materializing the settings fails (read.go:330)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				// rev is named only by materializeSettings' insert, not by the read after it.
				r2b4Exec(t, ctx, st, "ALTER TABLE workspace_settings RENAME COLUMN rev TO rev_gone")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.ListWorkspaces(ctx, "org_acme", false)
				return err
			}, "rev"},
		{"ListWorkspaces: a workspace row can't be read (read.go:343)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Wrong(t, ctx, st, b, "workspaces", "created_at", "id = 'ws_rel'", "not-a-number")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.ListWorkspaces(ctx, "org_acme", false)
				return err
			}, ""},
		{"GetWorkspace: materializing the settings fails (read.go:351)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Exec(t, ctx, st, "ALTER TABLE workspace_settings RENAME COLUMN rev TO rev_gone")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.GetWorkspace(ctx, "org_acme", "ws_rel")
				return err
			}, "rev"},
		{"ListAgents: an agent's workspace blocklist isn't JSON (read.go:474)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Wrong(t, ctx, st, b, "agent_profiles", "filters_workspace_blocklist", "id = 'ag_planner'", "not json")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.ListAgents(ctx, "org_acme")
				return err
			}, "workspace blocklist"},
		{"ListAgents: agents table gone (read.go:518)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Exec(t, ctx, st, "ALTER TABLE agents RENAME TO agents_gone")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.ListAgents(ctx, "org_acme")
				return err
			}, "agents"},
		{"GetMessage: the audience's agent ids aren't JSON (read.go:633)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Wrong(t, ctx, st, b, "messages", "audience_agent_ids", "id = 'msg_01'", "not json")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.GetMessage(ctx, "org_acme", "msg_01")
				return err
			}, "audience"},
		{"ListReceipts: a receipt row can't be read (read.go:787)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Wrong(t, ctx, st, b, "receipts", "created_at", "id = 'msg_01:ag_builder'", "not-a-number")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.ListReceipts(ctx, "org_acme", "msg_01")
				return err
			}, ""},
		{"GetThread: the participants aren't JSON (read.go:834)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Wrong(t, ctx, st, b, "threads", "participants", "id = 'msg_01'", "not json")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.GetThread(ctx, "org_acme", "msg_01")
				return err
			}, "participants"},
		{"GetContextNote: the tags aren't JSON (read.go:898)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Wrong(t, ctx, st, b, "context_notes", "tags", "id = 'nt_1'", "not json")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.GetContextNote(ctx, "org_acme", "nt_1")
				return err
			}, "tags"},
		{"ListContextNoteVersions: a version row can't be read (read.go:936)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Wrong(t, ctx, st, b, "context_note_versions", "at", "id = 'nt_1@1'", "not-a-number")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.ListContextNoteVersions(ctx, "org_acme", "nt_1")
				return err
			}, ""},
		{"ListContextNoteVersions: a version's tags aren't JSON (read.go:940)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Wrong(t, ctx, st, b, "context_note_versions", "tags", "id = 'nt_1@1'", "not json")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.ListContextNoteVersions(ctx, "org_acme", "nt_1")
				return err
			}, ""},
		{"ListAuditEvents: an event row can't be read (read.go:1009)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Wrong(t, ctx, st, b, "audit_events", "at", "id = 'ev_1'", "not-a-number")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.ListAuditEvents(ctx, "org_acme", store.AuditFilter{})
				return err
			}, ""},
		{"GetOrgSettings: settings table gone (read.go:1050)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Exec(t, ctx, st, "ALTER TABLE org_settings RENAME TO org_settings_gone")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.GetOrgSettings(ctx, "org_acme")
				return err
			}, "org_settings"},
		{"GetNotifications: preferences table gone (read.go:1068)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Exec(t, ctx, st, "ALTER TABLE notification_preferences RENAME TO notification_preferences_gone")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.GetNotifications(ctx, "org_acme", "u_dana")
				return err
			}, "notification_preferences"},
		{"ListAgentMembers: a membership row can't be read (agentaccess.go:544)",
			func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				r2b4Wrong(t, ctx, st, b, "workspace_memberships", "added_at", "workspace_id = 'ws_rel' AND member_kind = 'agent'", "not-a-number")
			},
			func(ctx context.Context, st *store.Store) error {
				_, err := st.ListAgentMembers(ctx, "org_acme", "ws_rel")
				return err
			}, ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
				if err := row.call(ctx, st); err != nil {
					t.Fatalf("before the fault: %v", err)
				}
				row.prep(t, ctx, st, b)
				// A fault that changes a column's type (Postgres) leaves a
				// plan prepared against the old type behind, and the server
				// answers "cached plan must not change result type" instead of
				// the read's own error. Read through a fresh pool so the fault
				// is what fails the call. Migrations are version-gated, so
				// opening again does not touch the faulted schema.
				st = storetest.Open(t, b)
				err := row.call(ctx, st)
				if err == nil || errors.Is(err, store.ErrNotFound) {
					t.Fatalf("err = %v, want a read error", err)
				}
				if !strings.Contains(err.Error(), row.want) {
					t.Fatalf("err = %v, want it to mention %q", err, row.want)
				}
			})
		})
	}
}

// TestR2B4ReadEffects: the read branches that shape what comes back.
func TestR2B4ReadEffects(t *testing.T) {
	t.Parallel()
	t.Run("a list limit over MaxLimit returns MaxLimit rows (read.go:30)", func(t *testing.T) {
		t.Parallel()
		r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
			tx, err := st.DB().BeginTx(ctx, nil)
			check(t, err)
			for i := range store.MaxLimit + 1 {
				if _, err := tx.ExecContext(ctx, r2b4Audit("ev_r2b4_"+r2b4Itoa(int64(i)), "NULL", 1_000+int64(i), "NULL")); err != nil {
					t.Fatal(err)
				}
			}
			check(t, tx.Commit())
			evs, err := st.ListAuditEvents(ctx, "org_acme", store.AuditFilter{Limit: store.MaxLimit + 5})
			check(t, err)
			eq(t, "rows", len(evs), store.MaxLimit)
		})
	})
	t.Run("an audit actor's via is read back (read.go:76)", func(t *testing.T) {
		t.Parallel()
		r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
			r2b4Exec(t, ctx, st, r2b4Audit("ev_r2b4_via", "NULL", 2_000_000_000_000, "'agent', 'ag_planner', 'Planner'"))
			evs, err := st.ListAuditEvents(ctx, "org_acme", store.AuditFilter{})
			check(t, err)
			for _, e := range evs {
				if e.ID == "ev_r2b4_via" {
					eq(t, "via", e.Actor.Via, &store.ActorVia{Kind: "agent", ID: "ag_planner", Label: "Planner"})
					return
				}
			}
			t.Fatal("ev_r2b4_via not listed")
		})
	})
	t.Run("a rotated agent token keeps the previous one (read.go:110)", func(t *testing.T) {
		t.Parallel()
		r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
			before, err := st.GetAgent(ctx, "org_acme", "ag_planner")
			check(t, err)
			if before.Token.Previous != nil {
				t.Fatalf("seed already has a previous token: %+v", before.Token.Previous)
			}
			if _, err := st.RotateAgentToken(ctx, "org_acme", "ag_planner", store.IssuedToken{Hash: "r2b4-new", Prefix: "dsp_ag_", Last4: "nnnn"}, r2b4By, seedNow, 30); err != nil {
				t.Fatal(err)
			}
			after, err := st.GetAgent(ctx, "org_acme", "ag_planner")
			check(t, err)
			if after.Token.Previous == nil {
				t.Fatal("no previous token after a rotation")
			}
			eq(t, "previous", [2]string{after.Token.Previous.Prefix, after.Token.Previous.Last4}, [2]string{before.Token.Current.Prefix, before.Token.Current.Last4})
		})
	})
	t.Run("an org with no workspaces lists none (read.go:306)", func(t *testing.T) {
		t.Parallel()
		r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
			r2b4Exec(t, ctx, st, r2b4Org)
			ws, err := st.ListWorkspaces(ctx, "org_r2b4", true)
			check(t, err)
			eq(t, "workspaces", len(ws), 0)
		})
	})
	t.Run("an org with no agents lists none (read.go:488)", func(t *testing.T) {
		t.Parallel()
		r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
			r2b4Exec(t, ctx, st, r2b4Org)
			as, err := st.ListAgents(ctx, "org_r2b4")
			check(t, err)
			eq(t, "agents", len(as), 0)
		})
	})
	t.Run("a message sent by a user names the user (read.go:640)", func(t *testing.T) {
		t.Parallel()
		r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
			r2b4Exec(t, ctx, st, "UPDATE messages SET sent_via_channel = 'api_console', sent_via_user_id = 'u_r2b4', sent_via_sidecar_id = NULL WHERE id = 'msg_01'")
			m, err := st.GetMessage(ctx, "org_acme", "msg_01")
			check(t, err)
			eq(t, "sent via id", m.SentViaID, "u_r2b4")
		})
	})
	t.Run("a removed receipt reads back its removal (read.go:793)", func(t *testing.T) {
		t.Parallel()
		r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
			r2b4Exec(t, ctx, st, "UPDATE receipts SET removed_at = 1700000000000, removed_reason = 'r2b4 reason', removed_final = TRUE, removed_cause = 'r2b4 cause' WHERE id = 'msg_01:ag_builder'")
			rs, err := st.ListReceipts(ctx, "org_acme", "msg_01")
			check(t, err)
			for _, r := range rs {
				if r.ID == "msg_01:ag_builder" {
					if r.Removed == nil {
						t.Fatal("Removed is nil")
					}
					eq(t, "removed", [3]any{r.Removed.Reason, r.Removed.Final, r.Removed.Cause}, [3]any{"r2b4 reason", true, "r2b4 cause"})
					return
				}
			}
			t.Fatal("msg_01:ag_builder not listed")
		})
	})
	t.Run("a non-admin's empty workspace list sees only org-level events (read.go:987)", func(t *testing.T) {
		t.Parallel()
		r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
			r2b4Exec(t, ctx, st, r2b4Audit("ev_r2b4_org", "NULL", 2_000_000_000_000, "NULL"))
			all, err := st.ListAuditEvents(ctx, "org_acme", store.AuditFilter{})
			check(t, err)
			withWS := 0
			for _, e := range all {
				if e.WorkspaceID != "" {
					withWS++
				}
			}
			if withWS == 0 {
				t.Fatal("the seed has no workspace event to hide")
			}
			evs, err := st.ListAuditEvents(ctx, "org_acme", store.AuditFilter{VisibleWorkspaces: []string{}})
			check(t, err)
			eq(t, "events", ids(evs, func(e store.AuditEvent) string { return e.WorkspaceID + "|" + e.ID })[0:1], []string{"|ev_r2b4_org"})
			for _, e := range evs {
				if e.WorkspaceID != "" {
					t.Fatalf("event %s in workspace %s is visible", e.ID, e.WorkspaceID)
				}
			}
		})
	})
	t.Run("an org with no settings row gets the defaults (read.go:1047)", func(t *testing.T) {
		t.Parallel()
		r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
			r2b4Exec(t, ctx, st, r2b4Org)
			s, err := st.GetOrgSettings(ctx, "org_r2b4")
			check(t, err)
			eq(t, "settings", s, store.OrgSettings{OrgID: "org_r2b4"})
		})
	})
}

// r2b4Enrol registers a new agent in ws_rel with known token hashes.
func r2b4Enrol(t *testing.T, ctx context.Context, st *store.Store) store.Enrolled {
	t.Helper()
	e, err := st.EnrollAgentInWorkspace(ctx, store.EnrollAgent{
		OrgID: "org_acme", WorkspaceID: "ws_rel", Label: "r2b4 agent",
		AgentToken: &store.IssuedToken{Hash: "r2b4-agent", Prefix: "dsp_ag_", Last4: "aaaa"},
		WSToken:    store.IssuedToken{Hash: "r2b4-ws", Prefix: "dsp_ws_", Last4: "wwww"},
		By:         r2b4By, Now: seedNow, AuditRetDays: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// TestR2B4AgentAccess: the access ladder and the token calls, on an agent
// enrolled with known token hashes.
func TestR2B4AgentAccess(t *testing.T) {
	t.Parallel()
	t.Run("the ladder", func(t *testing.T) {
		t.Parallel()
		for _, row := range []struct {
			name  string
			prep  func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend, agentID string)
			agent string // the agent token hash to look up
			at    time.Duration
			check func(t *testing.T, a store.AgentAccess, err error)
		}{
			{"the previous agent token works in its grace period (agentaccess.go:51)",
				func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend, id string) {
					if _, err := st.RotateAgentToken(ctx, "org_acme", id, store.IssuedToken{Hash: "r2b4-agent-2", Prefix: "dsp_ag_", Last4: "bbbb"}, r2b4By, seedNow, 30); err != nil {
						t.Fatal(err)
					}
				}, "r2b4-agent", time.Minute,
				func(t *testing.T, a store.AgentAccess, err error) {
					check(t, err)
					if a.ExpiresAt == nil || !a.ExpiresAt.Equal(seedNow.Add(store.TokenGrace)) {
						t.Fatalf("ExpiresAt = %v, want the end of the grace period %v", a.ExpiresAt, seedNow.Add(store.TokenGrace))
					}
				}},
			{"the previous agent token is refused after its grace period (agentaccess.go:56)",
				func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend, id string) {
					if _, err := st.RotateAgentToken(ctx, "org_acme", id, store.IssuedToken{Hash: "r2b4-agent-2", Prefix: "dsp_ag_", Last4: "bbbb"}, r2b4By, seedNow, 30); err != nil {
						t.Fatal(err)
					}
				}, "r2b4-agent", store.TokenGrace + time.Minute,
				func(t *testing.T, a store.AgentAccess, err error) { wantNotFound(t, "after the grace period", err) }},
			{"the previous token's own expiry wins when it is earlier (agentaccess.go:53)",
				func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend, id string) {
					if _, err := st.RotateAgentToken(ctx, "org_acme", id, store.IssuedToken{Hash: "r2b4-agent-2", Prefix: "dsp_ag_", Last4: "bbbb"}, r2b4By, seedNow, 30); err != nil {
						t.Fatal(err)
					}
					r2b4Exec(t, ctx, st, "UPDATE agent_profiles SET token_previous_digest_expires_at = "+r2b4Itoa(seedNow.Add(2*time.Minute).UnixMilli())+" WHERE id = '"+id+"'")
				}, "r2b4-agent", time.Minute,
				func(t *testing.T, a store.AgentAccess, err error) {
					check(t, err)
					if a.ExpiresAt == nil || !a.ExpiresAt.Equal(seedNow.Add(2*time.Minute)) {
						t.Fatalf("ExpiresAt = %v, want the token's own expiry %v", a.ExpiresAt, seedNow.Add(2*time.Minute))
					}
				}},
			{"membership_access gone (agentaccess.go:131)",
				func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend, id string) {
					r2b4Exec(t, ctx, st, "ALTER TABLE membership_access RENAME TO membership_access_gone")
				}, "r2b4-agent", 0,
				func(t *testing.T, a store.AgentAccess, err error) {
					if err == nil || errors.Is(err, store.ErrNotFound) || !strings.Contains(err.Error(), "membership_access") {
						t.Fatalf("err = %v, want the missing table", err)
					}
				}},
			{"the agent's own workspace blocklist isn't JSON (agentaccess.go:151)",
				func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend, id string) {
					r2b4Wrong(t, ctx, st, b, "agent_profiles", "filters_workspace_blocklist", "id = '"+id+"'", "not json")
				}, "r2b4-agent", 0,
				func(t *testing.T, a store.AgentAccess, err error) {
					if err == nil || errors.Is(err, store.ErrNotFound) {
						t.Fatalf("err = %v, want a JSON error", err)
					}
				}},
			{"the workspace blocklist table gone (agentaccess.go:158)",
				func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend, id string) {
					r2b4Exec(t, ctx, st, "ALTER TABLE workspace_settings_agent_blocklist RENAME TO workspace_settings_agent_blocklist_gone")
				}, "r2b4-agent", 0,
				func(t *testing.T, a store.AgentAccess, err error) {
					if err == nil || !strings.Contains(err.Error(), "workspace_settings_agent_blocklist") {
						t.Fatalf("err = %v, want the missing table", err)
					}
				}},
			{"the agent blocks the workspace itself (agentaccess.go:162)",
				func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend, id string) {
					r2b4Exec(t, ctx, st, `UPDATE agent_profiles SET filters_workspace_blocklist = '["ws_rel"]' WHERE id = '`+id+`'`)
				}, "r2b4-agent", 0,
				func(t *testing.T, a store.AgentAccess, err error) {
					check(t, err)
					eq(t, "refused", a.Refused, store.RuleAgentBlocksWS)
				}},
			{"the membership can't read or write (agentaccess.go:170, :176)",
				func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend, id string) {
					r2b4Exec(t, ctx, st, "UPDATE membership_access SET read = FALSE, write = FALSE WHERE member_id = '"+id+"'")
				}, "r2b4-agent", 0,
				func(t *testing.T, a store.AgentAccess, err error) {
					check(t, err)
					eq(t, "rules", [4]any{a.Read, a.ReadRule, a.Write, a.WriteRule}, [4]any{false, store.RuleMembership, false, store.RuleMembership})
				}},
			{"the agent's own filters refuse read and write (agentaccess.go:172, :178)",
				func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend, id string) {
					r2b4Exec(t, ctx, st, "UPDATE agent_profiles SET filters_read = FALSE, filters_write = FALSE WHERE id = '"+id+"'")
				}, "r2b4-agent", 0,
				func(t *testing.T, a store.AgentAccess, err error) {
					check(t, err)
					eq(t, "rules", [4]any{a.Read, a.ReadRule, a.Write, a.WriteRule}, [4]any{false, store.RuleAgentFilter, false, store.RuleAgentFilter})
				}},
		} {
			t.Run(row.name, func(t *testing.T) {
				t.Parallel()
				r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
					e := r2b4Enrol(t, ctx, st)
					a, err := st.LookupAgentAccess(ctx, "r2b4-agent", "r2b4-ws", seedNow)
					check(t, err)
					if a.Refused != "" || !a.Read || !a.Write {
						t.Fatalf("before the change: %+v", a)
					}
					row.prep(t, ctx, st, b, e.AgentID)
					a, err = st.LookupAgentAccess(ctx, row.agent, "r2b4-ws", seedNow.Add(row.at))
					row.check(t, a, err)
				})
			})
		}
	})

	t.Run("token calls fail", func(t *testing.T) {
		t.Parallel()
		for _, row := range []struct {
			name     string
			sql      string // run before the call; "" = none
			call     func(ctx context.Context, st *store.Store, agentID string) error
			notFound bool
			want     string
		}{
			{"Enroll: an unknown workspace (agentaccess.go:224)", "",
				func(ctx context.Context, st *store.Store, _ string) error {
					_, err := st.EnrollAgentInWorkspace(ctx, store.EnrollAgent{OrgID: "org_acme", WorkspaceID: "ws_nope", AgentID: "ag_planner", By: r2b4By, Now: seedNow})
					return err
				}, true, ""},
			{"Enroll: workspaces gone (agentaccess.go:227)", "ALTER TABLE workspaces RENAME TO workspaces_gone",
				func(ctx context.Context, st *store.Store, _ string) error {
					_, err := st.EnrollAgentInWorkspace(ctx, store.EnrollAgent{OrgID: "org_acme", WorkspaceID: "ws_rel", AgentID: "ag_planner", By: r2b4By, Now: seedNow})
					return err
				}, false, "workspaces"},
			{"Enroll: a new agent with no agent token (agentaccess.go:231)", "",
				func(ctx context.Context, st *store.Store, _ string) error {
					_, err := st.EnrollAgentInWorkspace(ctx, store.EnrollAgent{OrgID: "org_acme", WorkspaceID: "ws_rel", Label: "r2b4 new", By: r2b4By, Now: seedNow})
					return err
				}, false, "a new agent needs an agent token"},
			{"Enroll new: agents gone (agentaccess.go:237)", "ALTER TABLE agents RENAME TO agents_gone", r2b4EnrolNew, false, "agents"},
			{"Enroll new: the agent insert fails (agentaccess.go:246)", "ALTER TABLE agents RENAME COLUMN created_by_label TO created_by_label_gone", r2b4EnrolNew, false, "created_by_label"},
			{"Enroll new: agent_profiles gone (agentaccess.go:255)", "ALTER TABLE agent_profiles RENAME TO agent_profiles_gone", r2b4EnrolNew, false, "agent_profiles"},
			{"Enroll existing: an unknown agent (agentaccess.go:263)", "",
				func(ctx context.Context, st *store.Store, _ string) error {
					_, err := st.EnrollAgentInWorkspace(ctx, store.EnrollAgent{OrgID: "org_acme", WorkspaceID: "ws_sbx", AgentID: "ag_nope", WSToken: store.IssuedToken{Hash: "r2b4-ws-2"}, By: r2b4By, Now: seedNow})
					return err
				}, true, ""},
			{"Enroll existing: agents gone (agentaccess.go:266)", "ALTER TABLE agents RENAME TO agents_gone", r2b4EnrolExisting, false, "agents"},
			{"Enroll existing: workspace_memberships gone (agentaccess.go:272)", "ALTER TABLE workspace_memberships RENAME TO workspace_memberships_gone", r2b4EnrolExisting, false, "workspace_memberships"},
			{"Enroll: the membership insert fails (agentaccess.go:283)", "ALTER TABLE workspace_memberships RENAME COLUMN added_by_kind TO added_by_kind_gone", r2b4EnrolExisting, false, "added_by_kind"},
			{"Enroll: membership_access gone (agentaccess.go:292)", "ALTER TABLE membership_access RENAME TO membership_access_gone", r2b4EnrolExisting, false, "membership_access"},
			{"RotateWorkspaceToken: an agent not in the workspace (agentaccess.go:326)", "",
				func(ctx context.Context, st *store.Store, _ string) error {
					_, _, err := st.RotateWorkspaceToken(ctx, "org_acme", "ws_rel", "ag_nope", store.IssuedToken{Hash: "r2b4-ws-3"}, r2b4By, seedNow, 30)
					return err
				}, true, ""},
			{"RotateWorkspaceToken: the lookup fails (agentaccess.go:329)", "ALTER TABLE workspaces RENAME COLUMN status TO status_gone", r2b4RotateWS, false, "status"},
			{"RotateWorkspaceToken: the update fails (agentaccess.go:346)", "ALTER TABLE membership_access RENAME COLUMN token_rotated_by_kind TO token_rotated_by_kind_gone", r2b4RotateWS, false, "token_rotated_by_kind"},
			{"RevokeWorkspaceToken: an agent not in the workspace (agentaccess.go:412)", "",
				func(ctx context.Context, st *store.Store, _ string) error {
					_, err := st.RevokeWorkspaceToken(ctx, "org_acme", "ws_rel", "ag_nope", r2b4By, seedNow, 30)
					return err
				}, true, ""},
			{"RevokeWorkspaceToken: the lookup fails (agentaccess.go:415)", "ALTER TABLE agents RENAME COLUMN label TO label_gone", r2b4RevokeWS, false, "label"},
			{"RevokeWorkspaceToken: the update fails (agentaccess.go:422)", "ALTER TABLE membership_access RENAME COLUMN updated_by_label TO updated_by_label_gone", r2b4RevokeWS, false, "updated_by_label"},
			{"RotateAgentToken: an unknown agent (agentaccess.go:444)", "",
				func(ctx context.Context, st *store.Store, _ string) error {
					_, err := st.RotateAgentToken(ctx, "org_acme", "ag_nope", store.IssuedToken{Hash: "r2b4-agent-3"}, r2b4By, seedNow, 30)
					return err
				}, true, ""},
			{"RotateAgentToken: the lookup fails (agentaccess.go:447)", "ALTER TABLE agents RENAME COLUMN retired_at TO retired_at_gone", r2b4RotateAgent, false, "retired_at"},
			{"RotateAgentToken: the update fails (agentaccess.go:464)", "ALTER TABLE agent_profiles RENAME COLUMN token_rotated_by_kind TO token_rotated_by_kind_gone", r2b4RotateAgent, false, "token_rotated_by_kind"},
			{"RevokeAgent: an unknown agent (agentaccess.go:481)", "",
				func(ctx context.Context, st *store.Store, _ string) error {
					return st.RevokeAgent(ctx, "org_acme", "ag_nope", r2b4By, seedNow, 30)
				}, true, ""},
			{"RevokeAgent: the lookup fails (agentaccess.go:484)", "ALTER TABLE agents RENAME COLUMN label TO label_gone", r2b4RevokeAgent, false, "label"},
			{"RevokeAgent: the update fails (agentaccess.go:490)", "ALTER TABLE agent_profiles RENAME COLUMN revoked_at TO revoked_at_gone", r2b4RevokeAgent, false, "revoked_at"},
		} {
			t.Run(row.name, func(t *testing.T) {
				t.Parallel()
				r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
					e := r2b4Enrol(t, ctx, st)
					agents := r2b4Count(t, ctx, st, "SELECT COUNT(*) FROM agents")
					audits := r2b4Count(t, ctx, st, "SELECT COUNT(*) FROM audit_events")
					if row.sql != "" {
						r2b4Exec(t, ctx, st, row.sql)
					}
					err := row.call(ctx, st, e.AgentID)
					switch {
					case row.notFound:
						wantNotFound(t, row.name, err)
					case err == nil || errors.Is(err, store.ErrNotFound) || !strings.Contains(err.Error(), row.want):
						t.Fatalf("err = %v, want it to mention %q", err, row.want)
					}
					// Nothing was written: the call ran in one transaction.
					if !strings.Contains(row.sql, "RENAME TO agents_gone") {
						eq(t, "agents after", r2b4Count(t, ctx, st, "SELECT COUNT(*) FROM agents"), agents)
					}
					if !strings.Contains(row.sql, "RENAME TO audit_events_gone") {
						eq(t, "audit events after", r2b4Count(t, ctx, st, "SELECT COUNT(*) FROM audit_events"), audits)
					}
				})
			})
		}
	})

	t.Run("revoking a revoked agent changes nothing (agentaccess.go:484)", func(t *testing.T) {
		t.Parallel()
		r2b4Seeded(t, func(t *testing.T, ctx context.Context, st *store.Store, b storetest.Backend) {
			e := r2b4Enrol(t, ctx, st)
			check(t, st.RevokeAgent(ctx, "org_acme", e.AgentID, r2b4By, seedNow, 30))
			audits := r2b4Count(t, ctx, st, "SELECT COUNT(*) FROM audit_events")
			revokedAt := r2b4Count(t, ctx, st, "SELECT COUNT(*) FROM agent_profiles WHERE id = '"+e.AgentID+"' AND revoked_at = "+r2b4Itoa(seedNow.UnixMilli()))
			eq(t, "revoked once", revokedAt, 1)
			check(t, st.RevokeAgent(ctx, "org_acme", e.AgentID, r2b4By, seedNow.Add(time.Hour), 30))
			eq(t, "audit events", r2b4Count(t, ctx, st, "SELECT COUNT(*) FROM audit_events"), audits)
			eq(t, "revoked_at unchanged", r2b4Count(t, ctx, st, "SELECT COUNT(*) FROM agent_profiles WHERE id = '"+e.AgentID+"' AND revoked_at = "+r2b4Itoa(seedNow.UnixMilli())), 1)
		})
	})
}

func r2b4EnrolNew(ctx context.Context, st *store.Store, _ string) error {
	_, err := st.EnrollAgentInWorkspace(ctx, store.EnrollAgent{
		OrgID: "org_acme", WorkspaceID: "ws_rel", Label: "r2b4 new",
		AgentToken: &store.IssuedToken{Hash: "r2b4-agent-new", Prefix: "dsp_ag_", Last4: "cccc"},
		WSToken:    store.IssuedToken{Hash: "r2b4-ws-new", Prefix: "dsp_ws_", Last4: "dddd"},
		By:         r2b4By, Now: seedNow, AuditRetDays: 30,
	})
	return err
}

// r2b4EnrolExisting adds the enrolled agent to a second workspace.
func r2b4EnrolExisting(ctx context.Context, st *store.Store, agentID string) error {
	_, err := st.EnrollAgentInWorkspace(ctx, store.EnrollAgent{
		OrgID: "org_acme", WorkspaceID: "ws_sbx", AgentID: agentID,
		WSToken: store.IssuedToken{Hash: "r2b4-ws-sbx", Prefix: "dsp_ws_", Last4: "eeee"},
		By:      r2b4By, Now: seedNow, AuditRetDays: 30,
	})
	return err
}

func r2b4RotateWS(ctx context.Context, st *store.Store, agentID string) error {
	_, _, err := st.RotateWorkspaceToken(ctx, "org_acme", "ws_rel", agentID, store.IssuedToken{Hash: "r2b4-ws-rot", Prefix: "dsp_ws_", Last4: "ffff"}, r2b4By, seedNow, 30)
	return err
}

func r2b4RevokeWS(ctx context.Context, st *store.Store, agentID string) error {
	_, err := st.RevokeWorkspaceToken(ctx, "org_acme", "ws_rel", agentID, r2b4By, seedNow, 30)
	return err
}

func r2b4RotateAgent(ctx context.Context, st *store.Store, agentID string) error {
	_, err := st.RotateAgentToken(ctx, "org_acme", agentID, store.IssuedToken{Hash: "r2b4-agent-rot", Prefix: "dsp_ag_", Last4: "gggg"}, r2b4By, seedNow, 30)
	return err
}

func r2b4RevokeAgent(ctx context.Context, st *store.Store, agentID string) error {
	return st.RevokeAgent(ctx, "org_acme", agentID, r2b4By, seedNow, 30)
}
