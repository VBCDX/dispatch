package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/store/storetest"
)

// The error and fallback paths of the workspace and people admin API:
// bodies that don't parse, callers who may not see what they ask for, a
// database step that fails (each answers 500 with that step's own
// message, which names the line), and the JSON fallbacks.

const r2b2Org = "/api/v1/orgs/org_acme"

// r2b2Call sends raw as the body (none when empty), with the client's CSRF
// token on every method but GET.
func r2b2Call(h *harness, c *http.Client, method, path, raw string) *http.Response {
	h.t.Helper()
	var rd io.Reader
	if raw != "" {
		rd = strings.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(h.t.Context(), method, h.ts.URL+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	if raw != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		req.Header.Set(csrfHeader, h.csrfOf(c))
	}
	res, err := c.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { res.Body.Close() })
	return res
}

// r2b2Expect checks the status, the error code and the message (a prefix
// when msg ends in "*").
func r2b2Expect(t *testing.T, res *http.Response, status int, code, msg string) {
	t.Helper()
	// The whole body must be one error: a handler that went on after
	// refusing would append a second reply.
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	var e apiError
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatalf("body %q is not one JSON error: %v", raw, err)
	}
	okMsg := e.Message == msg
	if p, prefix := strings.CutSuffix(msg, "*"); prefix {
		okMsg = strings.HasPrefix(e.Message, p)
	}
	if res.StatusCode != status || e.Error != code || !okMsg {
		t.Fatalf("got %d %s %q, want %d %s %q", res.StatusCode, e.Error, e.Message, status, code, msg)
	}
}

// r2b2Unreadable stores text in an integer column of the rows where picks,
// so reading one of those rows fails with a Scan error while every other
// row (the caller's own included) still reads. Postgres needs the column
// to be text first.
func r2b2Unreadable(h *harness, b storetest.Backend, table, col, where string) {
	h.t.Helper()
	if b.Name == "postgres" {
		h.exec(fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE text USING %s::text", table, col, col))
	}
	h.exec(fmt.Sprintf("UPDATE %s SET %s = 'not-a-number' WHERE %s", table, col, where))
}

func TestR2AdminBadBodies(t *testing.T) {
	t.Parallel()
	rows := []struct{ name, method, path string }{
		{"create workspace: body is not JSON (decodeBody 100-102, handler 259-260)", http.MethodPost, r2b2Org + "/workspaces"},
		{"update workspace (286-287)", http.MethodPatch, r2b2Org + "/workspaces/ws_rel"},
		{"add member (423-424)", http.MethodPost, r2b2Org + "/workspaces/ws_rel/members"},
		{"update member (462-463)", http.MethodPatch, r2b2Org + "/workspaces/ws_rel/members/wm_rel_mia"},
		{"invite (871-872)", http.MethodPost, r2b2Org + "/invitations"},
		{"invitation preview (913-914)", http.MethodPost, "/api/v1/invitations/preview"},
		{"invitation accept (913-914)", http.MethodPost, "/api/v1/invitations/accept"},
		{"set org role (1012-1013)", http.MethodPatch, r2b2Org + "/people/u_mia"},
		{"suspend with a body that is not JSON (1037-1038)", http.MethodPost, r2b2Org + "/people/u_mia/suspend"},
	}
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		dana := h.as("u_dana")
		for _, row := range rows {
			t.Run(row.name, func(t *testing.T) {
				r2b2Expect(t, r2b2Call(h, dana, row.method, row.path, "{"), http.StatusBadRequest, "invalid", "bad request body: *")
			})
		}
	})
}

func TestR2AdminRefusals(t *testing.T) {
	t.Parallel()
	noOrg, noWS := "no such organization", "no such workspace"
	rows := []struct {
		name, user, method, path, body string
		status                         int
		code, msg                      string
	}{
		{"list members: not in the org (368-369)", "u_leo", http.MethodGet, r2b2Org + "/workspaces/ws_rel/members", "", 404, "not_found", noOrg},
		{"list members: no such workspace (372-373)", "u_dana", http.MethodGet, r2b2Org + "/workspaces/ws_nope/members", "", 404, "not_found", noWS},
		{"access: not in the org (514-515)", "u_leo", http.MethodGet, r2b2Org + "/workspaces/ws_rel/access", "", 404, "not_found", noOrg},
		{"access: no such workspace (518-519)", "u_dana", http.MethodGet, r2b2Org + "/workspaces/ws_nope/access", "", 404, "not_found", noWS},
		{"access check: not in the org (568-569)", "u_leo", http.MethodGet, r2b2Org + "/workspaces/ws_rel/access/check?agent=ag_planner", "", 404, "not_found", noOrg},
		{"access check: no such workspace (572-573)", "u_dana", http.MethodGet, r2b2Org + "/workspaces/ws_nope/access/check?agent=ag_planner", "", 404, "not_found", noWS},
		{"access check: an op that is not read, write or admin (579-581)", "u_dana", http.MethodGet, r2b2Org + "/workspaces/ws_rel/access/check?agent=ag_planner&op=delete", "", 400, "invalid", "op must be read, write or admin"},
		{"org audit: limit 0 (681-683)", "u_dana", http.MethodGet, r2b2Org + "/audit?limit=0", "", 400, "invalid", "limit must be a positive number"},
		{"org audit: limit not a number (681-683)", "u_dana", http.MethodGet, r2b2Org + "/audit?limit=x", "", 400, "invalid", "limit must be a positive number"},
		{"workspace audit: not in the org (755-756)", "u_leo", http.MethodGet, r2b2Org + "/workspaces/ws_rel/audit", "", 404, "not_found", noOrg},
		{"workspace audit: a bad limit (763-764)", "u_dana", http.MethodGet, r2b2Org + "/workspaces/ws_rel/audit?limit=0", "", 400, "invalid", "limit must be a positive number"},
		{"invitation preview: not an invitation token (950-951)", "u_dana", http.MethodPost, "/api/v1/invitations/preview", `{"token":"nope"}`, 404, "not_found", "no such invitation"},
		{"agents: not in the org (1175-1176)", "u_leo", http.MethodGet, r2b2Org + "/agents", "", 404, "not_found", noOrg},
	}
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		for _, row := range rows {
			t.Run(row.name, func(t *testing.T) {
				r2b2Expect(t, r2b2Call(h, h.as(row.user), row.method, row.path, row.body), row.status, row.code, row.msg)
			})
		}
	})
}

// Each row breaks one step of one handler on a fresh seeded server, then
// asserts the 500 and that step's own message, so a fault that landed on
// an earlier step (the session, the org view, another read) fails the row.
func TestR2AdminDatabaseFaults(t *testing.T) {
	t.Parallel()
	rename := func(table string) func(*harness, storetest.Backend) {
		return func(h *harness, _ storetest.Backend) {
			h.exec("ALTER TABLE " + table + " RENAME TO " + table + "_gone")
		}
	}
	renameCol := func(table, col string) func(*harness, storetest.Backend) {
		return func(h *harness, _ storetest.Backend) {
			h.exec("ALTER TABLE " + table + " RENAME COLUMN " + col + " TO " + col + "_gone")
		}
	}
	unreadable := func(table, col, where string) func(*harness, storetest.Backend) {
		return func(h *harness, b storetest.Backend) { r2b2Unreadable(h, b, table, col, where) }
	}
	// Sam's org membership: the caller's own (Dana's) still reads.
	samsMembership := unreadable("org_memberships", "joined_at", "id = 'om_acme_sam'")
	// Mia's membership of ws_rel: Dana's own memberships still read.
	miasWSMembership := unreadable("workspace_memberships", "added_at", "id = 'wm_rel_mia'")
	ws := r2b2Org + "/workspaces/ws_rel"
	rows := []struct {
		name         string
		fault        func(*harness, storetest.Backend)
		method, path string
		body, msg    string
	}{
		{"visibleWorkspace: the workspace read fails (115-117)", rename("workspace_settings"), http.MethodGet, ws + "/members", "", "get workspace failed"},
		{"workspaceResponse: the stats read fails (142-144)", rename("messages"), http.MethodPatch, ws, `{"description":"r2"}`, "workspace stats failed"},
		{"loadNames: the people read fails (198-199, 381-383)", samsMembership, http.MethodGet, ws + "/members", "", "load names failed"},
		{"loadNames: the agents read fails (205-206, 381-383)", rename("agents"), http.MethodGet, ws + "/members", "", "load names failed"},
		{"update workspace: the write fails (294-296, storeError 93)", rename("audit_events"), http.MethodPatch, ws, `{"description":"r2"}`, "workspace failed"},
		{"delete workspace: the write fails (306-308)", rename("audit_events"), http.MethodDelete, r2b2Org + "/workspaces/ws_sbx", "", "workspace failed"},
		{"list members: the members read fails (376-378)", miasWSMembership, http.MethodGet, ws + "/members", "", "list members failed"},
		{"add member: the names read after the add fails (443-445)", rename("agents"), http.MethodPost, ws + "/members", `{"kind":"user","id":"u_sam"}`, "load names failed"},
		{"update member: the write fails (467-469)", rename("audit_events"), http.MethodPatch, ws + "/members/wm_rel_mia", `{"write":false}`, "member failed"},
		{"access: the agents read fails (522-524)", rename("agents"), http.MethodGet, ws + "/access", "", "list agents failed"},
		{"access: the members read fails (527-529)", miasWSMembership, http.MethodGet, ws + "/access", "", "list members failed"},
		{"access check: the agent read fails (588-589)", rename("agents"), http.MethodGet, ws + "/access/check?agent=ag_planner", "", "get agent failed"},
		{"access check: the members read fails (595-597)", miasWSMembership, http.MethodGet, ws + "/access/check?agent=ag_planner", "", "list members failed"},
		{"audit: the events read fails (692-694)", rename("audit_events"), http.MethodGet, r2b2Org + "/audit", "", "list audit failed"},
		{"audit: the workspaces read fails (697-699)", rename("workspace_settings"), http.MethodGet, r2b2Org + "/audit", "", "list workspaces failed"},
		{"people: the members read fails (810-812)", samsMembership, http.MethodGet, r2b2Org + "/people", "", "list people failed"},
		{"people: the last-active read fails (820-822)", rename("audit_events"), http.MethodGet, r2b2Org + "/people", "", "last active failed"},
		{"people: the pending invitations read fails (825-827)", rename("invitations"), http.MethodGet, r2b2Org + "/people", "", "list invitations failed"},
		{"people: the invitation ids read fails (830-832)", renameCol("org_memberships", "invitation_id"), http.MethodGet, r2b2Org + "/people", "", "list invitations failed"},
		{"accept invitation: the invitation read fails (937)", rename("invitations"), http.MethodPost, "/api/v1/invitations/accept", `{"token":"dsp_inv_r2"}`, "invitation failed"},
		{"targetPerson: the people read fails (984-986)", samsMembership, http.MethodPatch, r2b2Org + "/people/u_mia", `{"role":"userAdmin"}`, "list people failed"},
		{"remove person: the write fails (1059-1061)", rename("audit_events"), http.MethodDelete, r2b2Org + "/people/u_mia", "", "person failed"},
		{"agents: the agents read fails (1151-1152, 1179-1181)", rename("agents"), http.MethodGet, r2b2Org + "/agents", "", "list agents failed"},
		{"agents: the agent memberships read fails (1155-1156)", unreadable("workspace_memberships", "added_at", "id = 'wm_rel_planner'"), http.MethodGet, r2b2Org + "/agents", "", "list agents failed"},
		{"agents: the workspaces read fails (1159-1160)", rename("workspace_settings"), http.MethodGet, r2b2Org + "/agents", "", "list agents failed"},
		{"agent detail: the agents read fails (1206-1208)", rename("agents"), http.MethodGet, r2b2Org + "/agents/ag_planner", "", "list agents failed"},
	}
	// A row's fault is destructive, so every row gets its own databases.
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			storetest.Run(t, func(t *testing.T, b storetest.Backend) {
				h := seededHarness(t, b)
				dana := h.as("u_dana")
				row.fault(h, b)
				r2b2Expect(t, r2b2Call(h, dana, row.method, row.path, row.body), http.StatusInternalServerError, "internal", row.msg)
			})
		})
	}
}

func TestR2AdminFallbacksAndDefaults(t *testing.T) {
	t.Parallel()
	ws := r2b2Org + "/workspaces/ws_rel"
	rows := []struct {
		name string
		run  func(t *testing.T, h *harness)
	}{
		{"default admins: active Owners and userAdmins, by name then id (396-403)", func(t *testing.T, h *harness) {
			// ws_rel loses its human admins; Mia and Sam become userAdmins
			// with the same name, so the id breaks the tie.
			h.exec("UPDATE workspace_memberships SET role = 'member' WHERE workspace_id = 'ws_rel' AND member_kind = 'user'")
			h.exec("UPDATE org_memberships SET role = 'userAdmin' WHERE id IN ('om_acme_sam', 'om_acme_mia')")
			same := []string{"u_mia", "u_sam"}
			// Eight more userAdmins of the same name: the list is built from a
			// map, and with this many entries its order is not the store's.
			for i := range 8 {
				u := h.createUser(fmt.Sprintf("r2b2-%d@acme.com", i), "r2b2-password-long-enough")
				h.exec(fmt.Sprintf(`INSERT INTO org_memberships (id, org_id, user_id, role, status, created_at, updated_at)
					VALUES ('om_r2b2_%d', 'org_acme', '%s', 'userAdmin', 'active', 1, 1)`, i, u.ID))
				same = append(same, u.ID)
			}
			h.exec("UPDATE users SET name = 'Same Name' WHERE id IN ('" + strings.Join(same, "', '") + "')")
			slices.Sort(same)
			want := "u_dana/Owner u_ravi/userAdmin"
			for _, id := range same {
				want += " " + id + "/userAdmin"
			}
			// Read ten times: an order that is right by chance is not.
			dana := h.as("u_dana")
			for range 10 {
				ids := []string{}
				for _, d := range decode[membersResponse](t, h.get(dana, ws+"/members", http.StatusOK)).DefaultAdmins {
					ids = append(ids, d.UserID+"/"+d.OrgRole)
				}
				if strings.Join(ids, " ") != want {
					t.Fatalf("default admins = %v, want %s", ids, want)
				}
			}
		}},
		{"access check: no op is a read check (576-577)", func(t *testing.T, h *harness) {
			res := h.get(h.as("u_dana"), ws+"/access/check?agent=ag_planner", http.StatusOK)
			if l := decode[ladderJSON](t, res); len(l.Steps) == 0 {
				t.Fatalf("ladder = %+v, want its steps", l)
			}
		}},
		{"audit: an actor's via is shown (712-713)", func(t *testing.T, h *harness) {
			now := time.Now().UnixMilli()
			h.exec(fmt.Sprintf(`INSERT INTO audit_events (id, org_id, workspace_id, app, shared, type, severity, at,
				actor_kind, actor_id, actor_label, actor_via_kind, actor_via_id, actor_via_label,
				object, result, trk, expire_at)
				VALUES ('ev_r2b2via', 'org_acme', NULL, 'dispatch', FALSE, 'admin', 'info', %d,
				'agent', 'ag_planner', 'planner', 'user', 'u_dana', 'Dana Keller',
				'r2b2 via', 'ok', 'TRKR2B2', %d)`, now, now+int64(time.Hour/time.Millisecond)))
			for _, e := range decode[auditResponse](t, h.get(h.as("u_dana"), r2b2Org+"/audit", http.StatusOK)).Events {
				if e.ID != "ev_r2b2via" {
					continue
				}
				if v := e.Actor.Via; v == nil || v.Kind != "user" || v.ID != "u_dana" || v.Label != "Dana Keller" {
					t.Fatalf("via = %+v, want user u_dana Dana Keller", v)
				}
				return
			}
			t.Fatal("the seeded event is not in the org audit")
		}},
		{"org audit: ?workspace= keeps that workspace's events only (739-740)", func(t *testing.T, h *harness) {
			dana := h.as("u_dana")
			h.write(dana, http.MethodPatch, ws, map[string]any{"description": "r2 rel"}, http.StatusOK)
			h.write(dana, http.MethodPatch, r2b2Org+"/workspaces/ws_inc", map[string]any{"description": "r2 inc"}, http.StatusOK)
			other := 0
			for _, e := range decode[auditResponse](t, h.get(dana, r2b2Org+"/audit", http.StatusOK)).Events {
				if e.Workspace != nil && e.Workspace.ID != "ws_rel" {
					other++
				}
			}
			if other == 0 {
				t.Fatal("precondition: the unfiltered audit has no other workspace's events")
			}
			es := decode[auditResponse](t, h.get(dana, r2b2Org+"/audit?workspace=ws_rel", http.StatusOK)).Events
			if len(es) == 0 {
				t.Fatal("no events for ws_rel")
			}
			for _, e := range es {
				if e.Workspace == nil || e.Workspace.ID != "ws_rel" {
					t.Fatalf("event %s is for %+v, want ws_rel only", e.ID, e.Workspace)
				}
			}
		}},
		{"actor: a person with no name is recorded by email (65-66)", func(t *testing.T, h *harness) {
			h.exec("UPDATE users SET name = '' WHERE id = 'u_dana'")
			dana := h.as("u_dana")
			h.write(dana, http.MethodPatch, ws, map[string]any{"description": "r2 nameless"}, http.StatusOK)
			es := decode[auditResponse](t, h.get(dana, ws+"/audit", http.StatusOK)).Events
			if len(es) == 0 || es[0].Actor.ID != "u_dana" || es[0].Actor.Label != "dana@acme.com" {
				t.Fatalf("newest event = %+v, want Dana labelled by her email", es)
			}
		}},
		{"label: a member with no name shows the email (220)", func(t *testing.T, h *harness) {
			h.exec("UPDATE users SET name = '' WHERE id = 'u_mia'")
			ms := decode[membersResponse](t, h.get(h.as("u_dana"), ws+"/members", http.StatusOK)).Members
			if m := findMember(ms, "user", "u_mia"); m == nil || m.Name != "mia@acme.com" {
				t.Fatalf("mia = %+v, want her email as the name", m)
			}
		}},
		{"label: an unknown principal shows its id (227)", func(t *testing.T, h *harness) {
			h.exec("UPDATE workspace_memberships SET added_by_kind = 'user', added_by_id = 'u_ghost' WHERE id = 'wm_rel_mia'")
			ms := decode[membersResponse](t, h.get(h.as("u_dana"), ws+"/members", http.StatusOK)).Members
			if m := findMember(ms, "user", "u_mia"); m == nil || m.AddedBy == nil || m.AddedBy.Label != "u_ghost" {
				t.Fatalf("mia = %+v, want added_by labelled u_ghost", m)
			}
		}},
		{"credential: a rotated agent token shows the previous one (183-184)", func(t *testing.T, h *harness) {
			dana := h.as("u_dana")
			rotate := r2b2Org + "/agents/ag_planner/token/rotate"
			h.write(dana, http.MethodPost, rotate, nil, http.StatusOK)
			first := decode[struct {
				Agent agentJSON `json:"agent"`
			}](t, h.get(dana, r2b2Org+"/agents/ag_planner", http.StatusOK)).Agent.Token
			if first == nil {
				t.Fatal("no token after the first rotation")
			}
			h.write(dana, http.MethodPost, rotate, nil, http.StatusOK)
			tok := decode[struct {
				Agent agentJSON `json:"agent"`
			}](t, h.get(dana, r2b2Org+"/agents/ag_planner", http.StatusOK)).Agent.Token
			if tok == nil || tok.Previous == nil || tok.Previous.Last4 != first.Current.Last4 {
				t.Fatalf("token = %+v, want the first token as previous (%s)", tok, first.Current.Last4)
			}
		}},
		{"orDefault: a blocked agent the org doesn't know shows its id (1237-1238)", func(t *testing.T, h *harness) {
			dana := h.as("u_dana")
			h.get(dana, ws+"/members", http.StatusOK) // the workspace's settings row exists from here
			h.exec("INSERT INTO workspace_settings_agent_blocklist (workspace_id, org_id, agent_id) VALUES ('ws_rel', 'org_acme', 'ag_ghost')")
			out := decode[struct {
				Blocklist []agentRefJSON `json:"blocklist"`
			}](t, h.get(dana, ws+"/access", http.StatusOK))
			for _, a := range out.Blocklist {
				if a.ID == "ag_ghost" {
					if a.Label != "ag_ghost" {
						t.Fatalf("label = %q, want the id", a.Label)
					}
					return
				}
			}
			t.Fatalf("blocklist = %+v, want ag_ghost in it", out.Blocklist)
		}},
	}
	// Every row changes rows, so every row gets its own databases.
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			storetest.Run(t, func(t *testing.T, b storetest.Backend) {
				row.run(t, seededHarness(t, b))
			})
		})
	}
}
