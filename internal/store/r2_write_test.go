package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/store"
)

// The write paths' refusals and failures: an org that cannot be locked, input
// outside its limits, and a statement that fails part way through a write.
// A failing statement is made by renaming the table (or the one column) it
// alone uses in the call, so the write stops on that line and nothing else.
// Every row runs on a fresh seeded store, so no fault leaks into another row.

var r2b1Dana = store.Actor{Kind: "user", ID: "u_dana", Label: "Dana"}

func r2b1Ptr[T any](v T) *T { return &v }

func r2b1Exec(t *testing.T, ctx context.Context, st *store.Store, q string, args ...any) {
	t.Helper()
	if _, err := st.DB().ExecContext(ctx, q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func r2b1Count(t *testing.T, ctx context.Context, st *store.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func r2b1Audits(t *testing.T, ctx context.Context, st *store.Store) int {
	t.Helper()
	return r2b1Count(t, ctx, st, "SELECT COUNT(*) FROM audit_events")
}

// r2b1WantInvalid checks err is a *store.ValidationError whose message is
// want, and that Error() returns that message.
func r2b1WantInvalid(t *testing.T, err error, want string) {
	t.Helper()
	var ve *store.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("got %v (%T), want a *store.ValidationError %q", err, err, want)
	}
	if !strings.Contains(ve.Msg, want) {
		t.Fatalf("message %q, want it to contain %q", ve.Msg, want)
	}
	if err.Error() != ve.Msg {
		t.Fatalf("Error() = %q, want the message %q", err.Error(), ve.Msg)
	}
}

// r2b1Writes is one call per write that takes the org lock first. setup,
// when set, puts the store in the state the call needs to succeed.
var r2b1Writes = []struct {
	name  string
	call  func(ctx context.Context, st *store.Store, org string, now time.Time) error
	setup func(ctx context.Context, st *store.Store) error
}{
	{"CreateWorkspace (write.go:327)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		_, err := st.CreateWorkspace(ctx, org, r2b1Dana, store.WorkspaceInput{Name: "r2 new"}, now)
		return err
	}, nil},
	{"UpdateWorkspace (write.go:380)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		_, err := st.UpdateWorkspace(ctx, org, "ws_rel", r2b1Dana, store.WorkspacePatch{Name: r2b1Ptr("r2 renamed")}, now)
		return err
	}, nil},
	{"DeleteWorkspace (write.go:481)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		return st.DeleteWorkspace(ctx, org, "ws_sbx", r2b1Dana, now)
	}, nil},
	{"AddWorkspaceMember (write.go:639)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		_, err := st.AddWorkspaceMember(ctx, org, "ws_rel", r2b1Dana, store.MemberInput{Kind: "user", ID: "u_sam", Role: store.WSRoleMember, Read: true}, now)
		return err
	}, nil},
	{"UpdateWorkspaceMember (write.go:715)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		_, err := st.UpdateWorkspaceMember(ctx, org, "ws_rel", "wm_rel_mia", r2b1Dana, store.MemberPatch{Role: r2b1Ptr(store.WSRoleAdmin)}, now)
		return err
	}, nil},
	{"RemoveWorkspaceMember (write.go:827)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		_, err := st.RemoveWorkspaceMember(ctx, org, "ws_rel", "wm_rel_mia", r2b1Dana, now)
		return err
	}, nil},
	{"SetWorkspaceBlock (write.go:968)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		_, err := st.SetWorkspaceBlock(ctx, org, "ws_rel", "ag_builder", true, r2b1Dana, now)
		return err
	}, nil},
	{"InviteToOrg (write.go:1087)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		_, err := st.InviteToOrg(ctx, org, "r2-new@example.com", "user", store.IssuedToken{Hash: strings.Repeat("ab", 32), Prefix: "dsp_inv_", Last4: "abab"}, r2b1Dana, now)
		return err
	}, nil},
	{"SetOrgRole (write.go:1154)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		_, err := st.SetOrgRole(ctx, org, "u_mia", "userAdmin", r2b1Dana, now)
		return err
	}, nil},
	{"SuspendOrgMember (write.go:1192)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		_, err := st.SuspendOrgMember(ctx, org, "u_mia", "r2", r2b1Dana, now)
		return err
	}, nil},
	{"ResumeOrgMember (write.go:1246)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		_, err := st.ResumeOrgMember(ctx, org, "u_mia", r2b1Dana, now)
		return err
	}, func(ctx context.Context, st *store.Store) error {
		_, err := st.SuspendOrgMember(ctx, "org_acme", "u_mia", "r2", r2b1Dana, seedNow)
		return err
	}},
	{"RemoveOrgMember (write.go:1294)", func(ctx context.Context, st *store.Store, org string, now time.Time) error {
		return st.RemoveOrgMember(ctx, org, "u_mia", r2b1Dana, now)
	}, nil},
}

// Every write takes the org lock first (lockOrg): a missing or deleted org is
// ErrNotFound, and a lock query that fails stops the write before it writes.
func TestWriteFailsWhenTheOrgCannotBeLocked(t *testing.T) {
	t.Parallel()
	t.Run("org missing (write.go:79-80)", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			before := r2b1Audits(t, ctx, st)
			_, err := st.CreateWorkspace(ctx, "org_nope", r2b1Dana, store.WorkspaceInput{Name: "r2 new"}, seedNow)
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("got %v, want ErrNotFound", err)
			}
			if after := r2b1Audits(t, ctx, st); after != before {
				t.Fatalf("audit rows %d -> %d: a refused write wrote", before, after)
			}
		})
	})
	t.Run("org not active (write.go:82-83)", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			r2b1Exec(t, ctx, st, "UPDATE orgs SET status = 'deleted' WHERE id = 'org_acme'")
			before := r2b1Count(t, ctx, st, "SELECT COUNT(*) FROM workspaces")
			_, err := st.CreateWorkspace(ctx, "org_acme", r2b1Dana, store.WorkspaceInput{Name: "r2 new"}, seedNow)
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("got %v, want ErrNotFound", err)
			}
			if after := r2b1Count(t, ctx, st, "SELECT COUNT(*) FROM workspaces"); after != before {
				t.Fatalf("workspaces %d -> %d: a write to a deleted org wrote", before, after)
			}
		})
	})
	for _, w := range r2b1Writes {
		t.Run("lock query fails: "+w.name, func(t *testing.T) {
			t.Parallel()
			// Control: without the fault the same call succeeds, so the
			// error below is the lock's and nothing else's.
			setup := func(t *testing.T, ctx context.Context, st *store.Store) {
				t.Helper()
				if w.setup != nil {
					check(t, w.setup(ctx, st))
				}
			}
			seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
				setup(t, ctx, st)
				if err := w.call(ctx, st, "org_acme", seedNow); err != nil {
					t.Fatalf("control, no fault: %v", err)
				}
			})
			seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
				setup(t, ctx, st)
				before := r2b1Audits(t, ctx, st)
				r2b1Exec(t, ctx, st, "ALTER TABLE orgs RENAME TO orgs_gone")
				err := w.call(ctx, st, "org_acme", seedNow)
				if err == nil || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrState) {
					t.Fatalf("got %v, want the lock query's own error", err)
				}
				if after := r2b1Audits(t, ctx, st); after != before {
					t.Fatalf("audit rows %d -> %d: the write went on after its lock failed", before, after)
				}
			})
		})
	}
}

// Input outside a workspace's or a membership's limits is a ValidationError
// (or ErrExists for a name in use), and nothing is written.
func TestWorkspaceWritesRefuseBadInput(t *testing.T) {
	t.Parallel()
	long := func(n int) string { return strings.Repeat("x", n) }
	for _, c := range []struct {
		name   string
		call   func(ctx context.Context, st *store.Store) error
		want   string // a ValidationError message part; "" with exists
		exists bool
	}{
		{"CreateWorkspace: name too long (write.go:236)", func(ctx context.Context, st *store.Store) error {
			_, err := st.CreateWorkspace(ctx, "org_acme", r2b1Dana, store.WorkspaceInput{Name: long(store.MaxWorkspaceName + 1)}, seedNow)
			return err
		}, "a workspace name is at most", false},
		{"CreateWorkspace: description too long (write.go:243-244, 322-323)", func(ctx context.Context, st *store.Store) error {
			_, err := st.CreateWorkspace(ctx, "org_acme", r2b1Dana, store.WorkspaceInput{Name: "r2 new", Description: long(store.MaxDescription + 1)}, seedNow)
			return err
		}, "the description is at most", false},
		{"CreateWorkspace: expiry 0 (write.go:246-247)", func(ctx context.Context, st *store.Store) error {
			_, err := st.CreateWorkspace(ctx, "org_acme", r2b1Dana, store.WorkspaceInput{Name: "r2 new", DefaultExpiryHours: r2b1Ptr(0)}, seedNow)
			return err
		}, "default expiry must be between", false},
		{"CreateWorkspace: expiry over the max (write.go:246-247)", func(ctx context.Context, st *store.Store) error {
			_, err := st.CreateWorkspace(ctx, "org_acme", r2b1Dana, store.WorkspaceInput{Name: "r2 new", DefaultExpiryHours: r2b1Ptr(store.MaxExpiryHours + 1)}, seedNow)
			return err
		}, "default expiry must be between", false},
		{"CreateWorkspace: retention over the max (write.go:249-250)", func(ctx context.Context, st *store.Store) error {
			_, err := st.CreateWorkspace(ctx, "org_acme", r2b1Dana, store.WorkspaceInput{Name: "r2 new", RetentionDays: store.MaxRetentionDays + 1}, seedNow)
			return err
		}, "retention must be between", false},
		{"UpdateWorkspace: empty name (write.go:392-393)", func(ctx context.Context, st *store.Store) error {
			_, err := st.UpdateWorkspace(ctx, "org_acme", "ws_rel", r2b1Dana, store.WorkspacePatch{Name: r2b1Ptr("  ")}, seedNow)
			return err
		}, "a workspace needs a name", false},
		{"UpdateWorkspace: retention 0 (write.go:405-406)", func(ctx context.Context, st *store.Store) error {
			_, err := st.UpdateWorkspace(ctx, "org_acme", "ws_rel", r2b1Dana, store.WorkspacePatch{RetentionDays: r2b1Ptr(0)}, seedNow)
			return err
		}, "retention must be between", false},
		{"UpdateWorkspace: another workspace's name (write.go:413-414)", func(ctx context.Context, st *store.Store) error {
			_, err := st.UpdateWorkspace(ctx, "org_acme", "ws_rel", r2b1Dana, store.WorkspacePatch{Name: r2b1Ptr("incidents")}, seedNow)
			return err
		}, "", true},
		{"AddWorkspaceMember: unknown role (write.go:633-634)", func(ctx context.Context, st *store.Store) error {
			_, err := st.AddWorkspaceMember(ctx, "org_acme", "ws_rel", r2b1Dana, store.MemberInput{Kind: "user", ID: "u_sam", Role: "boss", Read: true}, seedNow)
			return err
		}, "role must be", false},
		{"AddWorkspaceMember: neither user nor agent (write.go:621)", func(ctx context.Context, st *store.Store) error {
			_, err := st.AddWorkspaceMember(ctx, "org_acme", "ws_rel", r2b1Dana, store.MemberInput{Kind: "robot", ID: "r2", Role: store.WSRoleMember, Read: true}, seedNow)
			return err
		}, "a member is a user or an agent", false},
		{"UpdateWorkspaceMember: unknown role (write.go:711-712)", func(ctx context.Context, st *store.Store) error {
			_, err := st.UpdateWorkspaceMember(ctx, "org_acme", "ws_rel", "wm_rel_mia", r2b1Dana, store.MemberPatch{Role: r2b1Ptr("boss")}, seedNow)
			return err
		}, "role must be", false},
		{"InviteToOrg: unknown role (write.go:1082-1083)", func(ctx context.Context, st *store.Store) error {
			_, err := st.InviteToOrg(ctx, "org_acme", "r2-new@example.com", "boss", store.IssuedToken{Hash: strings.Repeat("ab", 32), Prefix: "dsp_inv_", Last4: "abab"}, r2b1Dana, seedNow)
			return err
		}, "role must be Owner", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
				before := r2b1Audits(t, ctx, st)
				err := c.call(ctx, st)
				if c.exists {
					if !errors.Is(err, store.ErrExists) {
						t.Fatalf("got %v, want ErrExists", err)
					}
				} else {
					r2b1WantInvalid(t, err, c.want)
				}
				if after := r2b1Audits(t, ctx, st); after != before {
					t.Fatalf("audit rows %d -> %d: refused input was written", before, after)
				}
			})
		})
	}
}

// A statement that fails part way through a write stops it, and the
// transaction leaves nothing behind. Each fault breaks only the statement on
// the named line: the table or column it renames is not used earlier in the
// same call.
func TestWorkspaceWritesFailOnABrokenTable(t *testing.T) {
	t.Parallel()
	create := func(ctx context.Context, st *store.Store) error {
		_, err := st.CreateWorkspace(ctx, "org_acme", r2b1Dana, store.WorkspaceInput{Name: "r2 new"}, seedNow)
		return err
	}
	rename := func(ctx context.Context, st *store.Store) error {
		_, err := st.UpdateWorkspace(ctx, "org_acme", "ws_rel", r2b1Dana, store.WorkspacePatch{Name: r2b1Ptr("r2 renamed")}, seedNow)
		return err
	}
	describe := func(ctx context.Context, st *store.Store) error {
		_, err := st.UpdateWorkspace(ctx, "org_acme", "ws_rel", r2b1Dana, store.WorkspacePatch{Description: r2b1Ptr("r2 description")}, seedNow)
		return err
	}
	del := func(ctx context.Context, st *store.Store) error {
		return st.DeleteWorkspace(ctx, "org_acme", "ws_rel", r2b1Dana, seedNow)
	}
	newWorkspace := "SELECT COUNT(*) FROM workspaces WHERE name = 'r2 new'"
	relName := "SELECT COUNT(*) FROM workspaces WHERE id = 'ws_rel' AND name = 'Release train'"
	relActive := "SELECT COUNT(*) FROM workspaces WHERE id = 'ws_rel' AND status = 'active'"
	for _, c := range []struct {
		name  string
		fault string
		call  func(ctx context.Context, st *store.Store) error
		// unchanged is a COUNT(*) query that must read the same before and
		// after: the write left nothing behind.
		unchanged string
	}{
		{"CreateWorkspace: name check fails (write.go:330-331)", "ALTER TABLE workspaces RENAME TO workspaces_gone", create, "SELECT COUNT(*) FROM audit_events"},
		{"CreateWorkspace: workspace insert fails (write.go:338-339)", "ALTER TABLE workspaces RENAME COLUMN created_by_kind TO created_by_kind_gone", create, "SELECT COUNT(*) FROM audit_events"},
		{"CreateWorkspace: settings insert fails (write.go:344-345)", "ALTER TABLE workspace_settings RENAME TO workspace_settings_gone", create, newWorkspace},
		{"CreateWorkspace: audit insert fails (write.go:353-354)", "ALTER TABLE audit_events RENAME TO audit_events_gone", create, newWorkspace},
		{"CreateWorkspace: audit retention read fails (write.go:122-123)", "ALTER TABLE orgs RENAME COLUMN audit_retention_days TO audit_retention_days_gone", create, newWorkspace},
		{"CreateWorkspace: creator membership insert fails (write.go:360-361)", "ALTER TABLE workspace_memberships RENAME TO workspace_memberships_gone", create, newWorkspace},
		{"UpdateWorkspace: settings materialize fails (write.go:265-266)", "ALTER TABLE workspace_settings RENAME TO workspace_settings_gone", rename, relName},
		{"UpdateWorkspace: workspace read fails (write.go:269-270)", "ALTER TABLE workspaces RENAME COLUMN name TO name_gone", describe, "SELECT COUNT(*) FROM audit_events"},
		{"UpdateWorkspace: rename's audit insert fails (write.go:425-426)", "ALTER TABLE audit_events RENAME TO audit_events_gone", rename, relName},
		{"DeleteWorkspace: token revoke fails (write.go:496-497)", "ALTER TABLE membership_access RENAME TO membership_access_gone", del, relActive},
		{"DeleteWorkspace: audit insert fails (write.go:512)", "ALTER TABLE audit_events RENAME TO audit_events_gone", del, relActive},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
				// The check query never reads the table or column the fault
				// renames, so it runs the same before and after.
				before := r2b1Count(t, ctx, st, c.unchanged)
				r2b1Exec(t, ctx, st, c.fault)
				err := c.call(ctx, st)
				if err == nil || errors.Is(err, store.ErrNotFound) {
					t.Fatalf("got %v, want the broken statement's error", err)
				}
				if after := r2b1Count(t, ctx, st, c.unchanged); after != before {
					t.Fatalf("%s: %d -> %d: the failed write left a change", c.unchanged, before, after)
				}
			})
		})
	}
}

// The paths of the workspace and org writes that need a particular state,
// not a fault.
func TestWritesInAParticularState(t *testing.T) {
	t.Parallel()
	t.Run("UpdateWorkspace on a deleted workspace (write.go:272-273)", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			check(t, st.DeleteWorkspace(ctx, "org_acme", "ws_sbx", r2b1Dana, seedNow))
			_, err := st.UpdateWorkspace(ctx, "org_acme", "ws_sbx", r2b1Dana, store.WorkspacePatch{Name: r2b1Ptr("r2 renamed")}, seedNow)
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("got %v, want ErrNotFound", err)
			}
		})
	})
	t.Run("CreateWorkspace by an agent makes no member (write.go:356-357)", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			agent := store.Actor{Kind: "agent", ID: "ag_planner", Label: "planner"}
			w, err := st.CreateWorkspace(ctx, "org_acme", agent, store.WorkspaceInput{Name: "r2 by agent"}, seedNow)
			check(t, err)
			// The store's own read, not raw SQL: Postgres reads a "?" in raw
			// SQL as the JSONB key-exists operator, not a placeholder.
			if ms, err := st.ListWorkspaceMembers(ctx, "org_acme", w.ID); err != nil {
				t.Fatal(err)
			} else if len(ms) != 0 {
				t.Fatalf("an agent's new workspace has %d members, want 0", len(ms))
			}
			// A user's new workspace does get its creator as admin: the row
			// above is the agent branch, not a write that never adds members.
			u, err := st.CreateWorkspace(ctx, "org_acme", r2b1Dana, store.WorkspaceInput{Name: "r2 by user"}, seedNow)
			check(t, err)
			if ms, err := st.ListWorkspaceMembers(ctx, "org_acme", u.ID); err != nil {
				t.Fatal(err)
			} else if len(ms) != 1 || ms[0].Member.ID != "u_dana" {
				t.Fatalf("a user's new workspace has %d creator memberships, want 1 for u_dana: %+v", len(ms), ms)
			}
		})
	})
	t.Run("UpdateWorkspace with a stored retention of 0 uses the default (write.go:388-389)", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			// ws_sbx keeps 30 days, not the default, so only the 0 branch
			// can make the result the default.
			r2b1Exec(t, ctx, st, "UPDATE workspace_settings SET retention_days = 0 WHERE id = 'ws_sbx'")
			w, err := st.UpdateWorkspace(ctx, "org_acme", "ws_sbx", r2b1Dana, store.WorkspacePatch{Description: r2b1Ptr("r2 description")}, seedNow)
			check(t, err)
			if w.RetentionDays != store.DefaultRetention {
				t.Fatalf("retention %d, want the default %d", w.RetentionDays, store.DefaultRetention)
			}
		})
	})
	t.Run("UpdateWorkspace with nothing changed writes nothing (write.go:439-440)", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			was, err := st.GetWorkspace(ctx, "org_acme", "ws_rel")
			check(t, err)
			audits := r2b1Audits(t, ctx, st)
			w, err := st.UpdateWorkspace(ctx, "org_acme", "ws_rel", r2b1Dana, store.WorkspacePatch{
				Name: r2b1Ptr(was.Name), Description: r2b1Ptr(was.Description), RetentionDays: r2b1Ptr(was.RetentionDays),
			}, seedNow)
			check(t, err)
			if w.Rev != was.Rev {
				t.Fatalf("rev %d -> %d: a no-op update wrote", was.Rev, w.Rev)
			}
			if after := r2b1Audits(t, ctx, st); after != audits {
				t.Fatalf("audit rows %d -> %d: a no-op update was audited", audits, after)
			}
		})
	})
	t.Run("AddWorkspaceMember of a suspended person (write.go:604-605)", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			_, err := st.SuspendOrgMember(ctx, "org_acme", "u_sam", "r2", r2b1Dana, seedNow)
			check(t, err)
			_, err = st.AddWorkspaceMember(ctx, "org_acme", "ws_rel", r2b1Dana, store.MemberInput{Kind: "user", ID: "u_sam", Role: store.WSRoleMember, Read: true}, seedNow)
			r2b1WantInvalid(t, err, "suspended")
		})
	})
	t.Run("SetOrgRole for someone not in the org (write.go:1031-1032)", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			_, err := st.SetOrgRole(ctx, "org_acme", "u_nobody", "user", r2b1Dana, seedNow)
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("got %v, want ErrNotFound", err)
			}
		})
	})
	t.Run("SetOrgRole to the role already held writes nothing (write.go:1161-1162)", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			audits := r2b1Audits(t, ctx, st)
			m, err := st.SetOrgRole(ctx, "org_acme", "u_mia", "user", r2b1Dana, seedNow)
			check(t, err)
			if m.Role != "user" {
				t.Fatalf("role %q, want user", m.Role)
			}
			if after := r2b1Audits(t, ctx, st); after != audits {
				t.Fatalf("audit rows %d -> %d: an unchanged role was audited", audits, after)
			}
		})
	})
	t.Run("ResumeOrgMember of someone not suspended (write.go:1253-1254)", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			_, err := st.ResumeOrgMember(ctx, "org_acme", "u_mia", r2b1Dana, seedNow)
			if !errors.Is(err, store.ErrState) {
				t.Fatalf("got %v, want ErrState", err)
			}
		})
	})
	t.Run("AcceptInvitation whose membership row is gone (write.go:1448-1449, 1366)", func(t *testing.T) {
		t.Parallel()
		seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
			hash := strings.Repeat("cd", 32)
			_, err := st.InviteToOrg(ctx, "org_acme", "r2-invitee@example.com", "user", store.IssuedToken{Hash: hash, Prefix: "dsp_inv_", Last4: "cdcd"}, r2b1Dana, seedNow)
			check(t, err)
			// Literal, not a "?" placeholder: Postgres reads "?" as the JSONB
			// key-exists operator. hash is this test's own hex constant.
			r2b1Exec(t, ctx, st, "DELETE FROM org_memberships WHERE invitation_id = (SELECT id FROM invitations WHERE token_hash = '"+hash+"')")
			_, err = st.AcceptInvitation(ctx, hash, "u_mia", seedNow)
			var closed *store.InvitationClosedError
			if !errors.As(err, &closed) || closed.Status != "revoked" {
				t.Fatalf("got %v, want an InvitationClosedError revoked", err)
			}
			if got := err.Error(); got != "store: invitation revoked" {
				t.Fatalf("Error() = %q", got)
			}
		})
	})
}
