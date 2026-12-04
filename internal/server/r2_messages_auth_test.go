package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/config"
	"github.com/VBCDX/dispatch/internal/seed"
	"github.com/VBCDX/dispatch/internal/store/storetest"
)

// The error paths of the console's message, agent and token routes, of the
// console WebSocket's watch check, and of sign-in and sign-out. A database
// fault is made by renaming the one table (or column) the step under test
// reads first; the exact status, code and message then name that step.

const (
	r2b3WS  = "/api/v1/orgs/org_acme/workspaces/ws_rel"
	r2b3Org = "/api/v1/orgs/org_acme"
)

// r2b3Send sends a request with a raw body (nil for none) and the person's
// CSRF token.
func r2b3Send(h *harness, p person, method, path string, body *string) *http.Response {
	h.t.Helper()
	var rd *strings.Reader
	if body != nil {
		rd = strings.NewReader(*body)
	}
	var req *http.Request
	var err error
	if rd != nil {
		req, err = http.NewRequestWithContext(h.t.Context(), method, h.ts.URL+path, rd)
	} else {
		req, err = http.NewRequestWithContext(h.t.Context(), method, h.ts.URL+path, nil)
	}
	if err != nil {
		h.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(csrfHeader, p.csrf)
	res, err := p.c.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { res.Body.Close() })
	return res
}

func r2b3Body(s string) *string { return &s }

// r2b3Count is the number of rows a query counts. The ids in it are the
// test's own, written in as literals, so the same text runs on both backends.
func r2b3Count(t *testing.T, h *harness, query string) int {
	t.Helper()
	var n int
	if err := h.st.DB().QueryRowContext(context.Background(), query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// r2b3WantError checks the answer is exactly one error: the status, the code
// and the message, and nothing written after it (a handler that went on
// after refusing would append a second JSON value).
func r2b3WantError(t *testing.T, res *http.Response, status int, code, msg string) {
	t.Helper()
	body := readAll(t, res)
	if res.StatusCode != status {
		t.Fatalf("status %d, want %d: %s", res.StatusCode, status, body)
	}
	dec := json.NewDecoder(strings.NewReader(body))
	var e apiError
	if err := dec.Decode(&e); err != nil {
		t.Fatalf("body %q: %v", body, err)
	}
	if e.Error != code || e.Message != msg {
		t.Fatalf("error %q %q, want %q %q", e.Error, e.Message, code, msg)
	}
	if rest, _ := io.ReadAll(dec.Buffered()); strings.TrimSpace(string(rest)) != "" || dec.More() {
		t.Fatalf("more was written after the error: %q", body)
	}
}

func TestR2b3MessageAndAgentRouteErrors(t *testing.T) {
	t.Parallel()
	const label = "label must be 1 to 64 letters, digits, spaces, '.', '_' or '-'"
	rows := []struct {
		name   string
		user   string
		fault  string // SQL run after the session exists
		method string
		path   string
		body   *string
		status int
		code   string
		msg    string
	}{
		{"loadWorkspace: GetWorkspace fails (api_messages.go:53-56)", "u_dana", "ALTER TABLE workspace_settings RENAME TO workspace_settings_gone",
			"GET", r2b3WS + "/messages", nil, 500, "internal", "get workspace failed"},
		{"list messages: workspace not visible (api_messages.go:157-159)", "u_sam", "",
			"GET", r2b3WS + "/messages", nil, 404, "not_found", "no such workspace"},
		{"post message: workspace not visible (api_messages.go:237-239)", "u_sam", "",
			"POST", r2b3WS + "/messages", r2b3Body(`{"body":"hi"}`), 404, "not_found", "no such workspace"},
		{"list agents: workspace not visible (api_messages.go:273-275)", "u_sam", "",
			"GET", r2b3WS + "/agents", nil, 404, "not_found", "no such workspace"},
		{"rotate workspace token: workspace not visible (api_messages.go:371-373)", "u_sam", "",
			"POST", r2b3WS + "/agents/ag_builder/token/rotate", nil, 404, "not_found", "no such workspace"},
		{"revoke workspace token: workspace not visible (api_messages.go:399-401)", "u_sam", "",
			"POST", r2b3WS + "/agents/ag_builder/token/revoke", nil, 404, "not_found", "no such workspace"},
		{"rotate agent token: org not visible (api_messages.go:423-425)", "u_leo", "",
			"POST", r2b3Org + "/agents/ag_builder/token/rotate", nil, 404, "not_found", "no such organization"},
		{"revoke agent: org not visible (api_messages.go:449-451)", "u_leo", "",
			"POST", r2b3Org + "/agents/ag_builder/revoke", nil, 404, "not_found", "no such organization"},
		{"list messages: before is not a time (api_messages.go:167-170)", "u_dana", "",
			"GET", r2b3WS + "/messages?before=yesterday", nil, 400, "invalid", "before must be an RFC 3339 time"},
		{"list messages: ListMessages fails (api_messages.go:177-180)", "u_dana", "ALTER TABLE messages RENAME TO messages_gone",
			"GET", r2b3WS + "/messages", nil, 500, "internal", "list messages failed"},
		{"list messages: the people read fails (api_messages.go:182-185, 218-220)", "u_dana", "ALTER TABLE users RENAME COLUMN status TO status_gone",
			"GET", r2b3WS + "/messages", nil, 500, "internal", "author names failed"},
		{"list messages: the agents read fails (api_messages.go:182-185, 225-227)", "u_dana", "ALTER TABLE agents RENAME TO agents_gone",
			"GET", r2b3WS + "/messages", nil, 500, "internal", "author names failed"},
		{"post message: read but not write (api_messages.go:240-243)", "u_mia", "UPDATE membership_access SET write = false WHERE id = 'wm_rel_mia'",
			"POST", r2b3WS + "/messages", r2b3Body(`{"body":"hi"}`), 403, "forbidden", "you can read this workspace but not post to it"},
		{"post message: body over the limit (api_messages.go:245-248)", "u_dana", "",
			"POST", r2b3WS + "/messages", r2b3Body(`{"body":"` + strings.Repeat("x", agentMaxHTTPBody) + `"}`), 400, "invalid", "http: request body too large"},
		{"list agents: ListAgentMembers fails (api_messages.go:133-136, 277-280)", "u_dana", "ALTER TABLE agent_profiles RENAME TO agent_profiles_gone",
			"GET", r2b3WS + "/agents", nil, 500, "internal", "list agents failed"},
		{"enroll: body is not JSON (api_messages.go:314-317)", "u_dana", "",
			"POST", r2b3WS + "/agents", r2b3Body(`{`), 400, "invalid", "unexpected EOF"},
		{"enroll: label of 65 characters (api_messages.go:328-330, 358-360)", "u_dana", "",
			"POST", r2b3WS + "/agents", r2b3Body(`{"label":"` + strings.Repeat("a", 65) + `"}`), 400, "invalid", label},
		{"enroll: label with a slash (api_messages.go:328-330, 362-364)", "u_dana", "",
			"POST", r2b3WS + "/agents", r2b3Body(`{"label":"bad/label"}`), 400, "invalid", label},
		{"enroll: unknown agent_id (api_messages.go:340-342)", "u_dana", "",
			"POST", r2b3WS + "/agents", r2b3Body(`{"agent_id":"ag_nope"}`), 404, "not_found", "no such agent"},
		{"enroll: the store fails (api_messages.go:349-351)", "u_dana", "ALTER TABLE agents RENAME TO agents_gone",
			"POST", r2b3WS + "/agents", r2b3Body(`{"label":"fresh"}`), 500, "internal", "enroll agent failed"},
		{"rotate workspace token: not an admin (api_messages.go:374-377)", "u_mia", "",
			"POST", r2b3WS + "/agents/ag_builder/token/rotate", nil, 403, "forbidden", "only workspace admins and organization admins can rotate tokens"},
		{"rotate workspace token: agent not a member (api_messages.go:381-384)", "u_dana", "",
			"POST", r2b3WS + "/agents/ag_nope/token/rotate", nil, 404, "not_found", "that agent is not a member of this workspace"},
		{"rotate workspace token: the store fails (api_messages.go:385-388)", "u_dana", "ALTER TABLE agents RENAME TO agents_gone",
			"POST", r2b3WS + "/agents/ag_builder/token/rotate", nil, 500, "internal", "rotate token failed"},
		{"revoke workspace token: not an admin (api_messages.go:402-405)", "u_mia", "",
			"POST", r2b3WS + "/agents/ag_builder/token/revoke", nil, 403, "forbidden", "only workspace admins and organization admins can revoke tokens"},
		{"revoke workspace token: agent not a member (api_messages.go:407-410)", "u_dana", "",
			"POST", r2b3WS + "/agents/ag_nope/token/revoke", nil, 404, "not_found", "that agent is not a member of this workspace"},
		{"revoke workspace token: the store fails (api_messages.go:411-414)", "u_dana", "ALTER TABLE agents RENAME TO agents_gone",
			"POST", r2b3WS + "/agents/ag_builder/token/revoke", nil, 500, "internal", "revoke token failed"},
		{"rotate agent token: unknown agent (api_messages.go:433-436)", "u_dana", "",
			"POST", r2b3Org + "/agents/ag_nope/token/rotate", nil, 404, "not_found", "no such active agent"},
		{"rotate agent token: the store fails (api_messages.go:437-440)", "u_dana", "ALTER TABLE agent_profiles RENAME TO agent_profiles_gone",
			"POST", r2b3Org + "/agents/ag_builder/token/rotate", nil, 500, "internal", "rotate agent token failed"},
		{"revoke agent: not an org admin (api_messages.go:452-455)", "u_mia", "",
			"POST", r2b3Org + "/agents/ag_builder/revoke", nil, 403, "forbidden", "only organization Owners and user admins can revoke an agent"},
		{"revoke agent: unknown agent (api_messages.go:458-461)", "u_dana", "",
			"POST", r2b3Org + "/agents/ag_nope/revoke", nil, 404, "not_found", "no such agent"},
		{"revoke agent: the store fails (api_messages.go:462-465)", "u_dana", "ALTER TABLE agent_profiles RENAME TO agent_profiles_gone",
			"POST", r2b3Org + "/agents/ag_builder/revoke", nil, 500, "internal", "revoke agent failed"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			// One database per row: a fault renames a table for good.
			storetest.Run(t, func(t *testing.T, b storetest.Backend) {
				h := seededHarness(t, b)
				p := h.person(row.user)
				if row.fault != "" {
					h.exec(row.fault)
				}
				r2b3WantError(t, r2b3Send(h, p, row.method, row.path, row.body), row.status, row.code, row.msg)
			})
		})
	}
}

// GET .../agents answers the workspace's agent members, and whether the
// caller may administer them (api_messages.go:271-281).
func TestR2b3ListWorkspaceAgents(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		type out struct {
			Agents    []agentMemberJSON `json:"agents"`
			CanAdmin  bool              `json:"can_admin"`
			ServerURL string            `json:"server_url"`
		}
		for _, c := range []struct {
			user     string
			canAdmin bool
		}{{"u_dana", true}, {"u_mia", false}} {
			res := r2b3Send(h, h.person(c.user), "GET", r2b3WS+"/agents", nil)
			if res.StatusCode != http.StatusOK {
				t.Fatalf("%s: status %d: %s", c.user, res.StatusCode, readAll(t, res))
			}
			got := decode[out](t, res)
			ids := []string{}
			for _, a := range got.Agents {
				ids = append(ids, a.AgentID)
			}
			slices.Sort(ids)
			if want := []string{"ag_builder", "ag_deployer", "ag_planner", "ag_reviewer", "ag_scraper"}; !slices.Equal(ids, want) {
				t.Errorf("%s: agents %v, want the agent members of ws_rel %v", c.user, ids, want)
			}
			if got.CanAdmin != c.canAdmin {
				t.Errorf("%s: can_admin %v, want %v", c.user, got.CanAdmin, c.canAdmin)
			}
			if got.ServerURL != h.ts.URL {
				t.Errorf("%s: server_url %q, want %q", c.user, got.ServerURL, h.ts.URL)
			}
		}
	})
}

// A message whose body is stored as a blob lists its preview
// (api_messages.go:189-191), and a post that cannot reach the bus is a 503
// (api_messages.go:262-266).
func TestR2b3MessageBodiesAndAnUnreachableBus(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		h.runArchiver()
		dana := h.person("u_dana")
		res := r2b3Send(h, dana, "POST", r2b3WS+"/messages", r2b3Body(`{"body":"the full text"}`))
		if res.StatusCode != http.StatusCreated {
			t.Fatalf("post: %d: %s", res.StatusCode, readAll(t, res))
		}
		posted := decode[struct {
			Message struct {
				ID string `json:"id"`
			} `json:"message"`
		}](t, res).Message.ID
		// The archiver stores the message off the send path: wait for its row.
		deadline := time.Now().Add(wsEventWait)
		for r2b3Count(t, h, "SELECT COUNT(*) FROM messages WHERE id = '"+posted+"'") == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("message %s was never archived", posted)
			}
			select {
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			case <-time.After(20 * time.Millisecond):
			}
		}
		h.exec("UPDATE messages SET body_storage = 'blob', body_blob_id = 'blob_r2', body_bytes = 13, body_preview = 'the preview' WHERE id = '" + posted + "'")
		res = r2b3Send(h, dana, "GET", r2b3WS+"/messages", nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("list: %d: %s", res.StatusCode, readAll(t, res))
		}
		found := false
		for _, m := range decode[struct {
			Messages []messageJSON `json:"messages"`
		}](t, res).Messages {
			if m.ID == posted {
				found = true
				if m.Body != "the preview" {
					t.Errorf("a blob-stored body lists as %q, want its preview", m.Body)
				}
			}
		}
		if !found {
			t.Fatalf("message %s is not listed", posted)
		}

		h.srv.bus.Conn().Close()
		r2b3WantError(t, r2b3Send(h, dana, "POST", r2b3WS+"/messages", r2b3Body(`{"body":"after"}`)),
			503, "unavailable", "send failed; try again")
	})
}

// The console WebSocket's watch runs the read API's visibility rule
// (userCanSeeWorkspace, api_messages.go:63-101). Mia is a plain member of
// ws_rel, so every step of the rule runs for her.
func TestR2b3WatchVisibilityErrors(t *testing.T) {
	t.Parallel()
	rows := []struct {
		name      string
		org, ws   string
		fault     string
		wantError string
	}{
		{"no org or workspace (api_messages.go:64-66)", "", "", "", "no such workspace"},
		// The empty ids are refused before any read: with the org membership
		// table gone, a read would answer "watch failed".
		{"no org or workspace, and no database read (api_messages.go:64-66)", "", "", "ALTER TABLE org_memberships RENAME TO org_memberships_gone", "no such workspace"},
		{"org membership read fails (api_messages.go:71-73)", "org_acme", "ws_rel", "ALTER TABLE org_memberships RENAME TO org_memberships_gone", "watch failed"},
		{"org not active (api_messages.go:75-77)", "org_acme", "ws_rel", "UPDATE orgs SET status = 'deleted' WHERE id = 'org_acme'", "no such workspace"},
		{"org read fails (api_messages.go:78-80)", "org_acme", "ws_rel", "ALTER TABLE orgs RENAME COLUMN audit_retention_days TO audit_retention_days_gone", "watch failed"},
		{"workspace read fails (api_messages.go:85-87)", "org_acme", "ws_rel", "ALTER TABLE workspace_settings RENAME TO workspace_settings_gone", "watch failed"},
		{"workspace membership read fails (api_messages.go:92-94)", "org_acme", "ws_rel", "ALTER TABLE membership_access RENAME TO membership_access_gone", "watch failed"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			// One database per row: a fault renames a table for good.
			storetest.Run(t, func(t *testing.T, b storetest.Backend) {
				h := seededHarness(t, b)
				w := h.mustDialWS(h.person("u_mia").c)
				if row.fault != "" {
					h.exec(row.fault)
				}
				w.send(wsIn{Op: "watch", ID: "w1", Org: row.org, Workspace: row.ws})
				out, err := w.recv(wsEventWait)
				if err != nil {
					t.Fatal(err)
				}
				if out.Op != "error" || out.Error != row.wantError {
					t.Fatalf("watch answered %+v, want an error frame %q", out, row.wantError)
				}
			})
		})
	}
}

// Local sign-in and sign-out (auth_handlers.go:140-254). Every sign-in
// failure is a 500 "sign-in failed", so each row also checks how far the
// sign-in got: whether a session row was written.
func TestR2b3LocalSignInErrors(t *testing.T) {
	t.Parallel()
	const email, password = "r2b3@example.com", "a long enough password"
	rows := []struct {
		name     string
		fault    string
		status   int
		code     string
		sessions int // session rows the request leaves for the user
	}{
		{"credential lookup fails (auth_handlers.go:141-145)", "ALTER TABLE identities RENAME TO identities_gone", 500, "internal", 0},
		{"stored hash is unreadable (auth_handlers.go:155-157)", "UPDATE identities SET password_hash = 'garbage'", 401, "invalid_credentials", 0},
		{"user read after the session fails (auth_handlers.go:181-186)", "ALTER TABLE users RENAME COLUMN created_at TO created_at_gone", 500, "internal", 1},
		{"session write fails (auth_handlers.go:175-180)", "ALTER TABLE sessions RENAME COLUMN csrf_token TO csrf_token_gone", 500, "internal", 0},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			// One database per row: a fault renames a table for good.
			storetest.Run(t, func(t *testing.T, b storetest.Backend) {
				h := newHarness(t, b, config.AuthLocal, nil)
				u := h.createUser(email, password)
				h.exec(row.fault)
				res := h.login(h.client(), email, password)
				if res.StatusCode != row.status {
					t.Fatalf("status %d, want %d: %s", res.StatusCode, row.status, readAll(t, res))
				}
				if e := decode[apiError](t, res); e.Error != row.code {
					t.Fatalf("code %q, want %q", e.Error, row.code)
				}
				if n := r2b3Count(t, h, "SELECT COUNT(*) FROM sessions WHERE user_id = '"+u.ID+"'"); n != row.sessions {
					t.Fatalf("%d session rows, want %d", n, row.sessions)
				}
			})
		})
	}
}

// Stamping the user's last sign-in is a nicety, not part of authentication:
// when the write fails, the sign-in still succeeds and the session is still
// written (auth_handlers.go:195-201).
func TestR2b3ASignInWhoseStampFailsStillSignsIn(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := newHarness(t, b, config.AuthLocal, nil)
		u := h.createUser("stamp@example.com", "a long enough password")
		h.exec("ALTER TABLE users RENAME COLUMN last_sign_in_at TO last_sign_in_at_gone")
		res := h.login(h.client(), "stamp@example.com", "a long enough password")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("sign-in with a failed last-sign-in stamp: %d: %s", res.StatusCode, readAll(t, res))
		}
		if n := r2b3Count(t, h, "SELECT COUNT(*) FROM sessions WHERE user_id = '"+u.ID+"'"); n != 1 {
			t.Fatalf("%d session rows, want 1", n)
		}
	})
}

// With demo data on, a first sign-in whose join of the demo org fails still
// signs in; the user is simply not in the org (auth_handlers.go:209-210).
func TestR2b3FirstSignInSurvivesAFailedDemoJoin(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		h.cfg.SeedDemoData = true
		u := h.createUser("first@example.com", "a long enough password")
		h.exec("ALTER TABLE org_memberships RENAME TO org_memberships_gone")
		res := h.login(h.client(), "first@example.com", "a long enough password")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("sign-in with a failed demo join: %d: %s", res.StatusCode, readAll(t, res))
		}
		h.exec("ALTER TABLE org_memberships_gone RENAME TO org_memberships")
		if n := r2b3Count(t, h, "SELECT COUNT(*) FROM org_memberships WHERE org_id = '"+seed.DemoOrgID+"' AND user_id = '"+u.ID+"'"); n != 0 {
			t.Fatalf("the failed join left %d memberships", n)
		}
	})
}

func TestR2b3SignOut(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)

		// No session cookie: signed out already (auth_handlers.go:235-240).
		res := h.do(h.client(), http.MethodPost, "/api/auth/logout", nil, nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("logout without a session: %d", res.StatusCode)
		}
		cleared := false
		for _, ck := range res.Cookies() {
			if ck.Name == h.srv.cookieName() && ck.MaxAge < 0 {
				cleared = true
			}
		}
		if !cleared {
			t.Error("logout without a session did not clear the session cookie")
		}
		if got := decode[map[string]string](t, res)["redirect_url"]; got != "/" {
			t.Errorf("redirect_url %q, want /", got)
		}

		// The session read fails (auth_handlers.go:241-245).
		p := h.person("u_dana")
		h.exec("ALTER TABLE sessions RENAME TO sessions_gone")
		r2b3WantError(t, r2b3Send(h, p, "POST", "/api/auth/logout", nil), 500, "internal", "sign-out failed")
	})
}

func TestR2b3OIDCCallbackInLocalMode(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := newHarness(t, b, config.AuthLocal, nil)
		// auth_handlers.go:304-307
		res := h.do(h.client(), http.MethodGet, "/auth/oidc/callback?code=x&state=y", nil, nil)
		if res.StatusCode != http.StatusFound || res.Header.Get("Location") != "/?error=zitadel_not_enabled" {
			t.Fatalf("callback in local mode = %d → %q", res.StatusCode, res.Header.Get("Location"))
		}
	})
}

// A Zitadel callback that the store cannot finish (auth_handlers.go:321-332).
func TestR2b3OIDCCallbackStoreErrors(t *testing.T) {
	t.Parallel()
	rows := []struct{ name, fault string }{
		{"the user cannot be linked (auth_handlers.go:322-326)", "ALTER TABLE identities RENAME TO identities_gone"},
		{"the session cannot be stored (auth_handlers.go:328-332)", "ALTER TABLE sessions RENAME TO sessions_gone"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			// One database per row: a fault renames a table for good.
			storetest.Run(t, func(t *testing.T, b storetest.Backend) {
				h := newHarness(t, b, config.AuthZitadel, nil)
				c := h.client()
				callback := h.oidcFlow(c)
				h.exec(row.fault)
				res := h.do(c, http.MethodGet, callback, nil, nil)
				if res.StatusCode != http.StatusFound || res.Header.Get("Location") != "/?error=signin_failed" {
					t.Fatalf("callback = %d → %q, want 302 → /?error=signin_failed", res.StatusCode, res.Header.Get("Location"))
				}
				for _, ck := range res.Cookies() {
					if ck.Name == h.srv.cookieName() && ck.MaxAge >= 0 && ck.Value != "" {
						t.Fatal("a failed callback set a session cookie")
					}
				}
			})
		})
	}
}

// Zitadel's back-channel logout (auth_handlers.go:349-382).
func TestR2b3BackchannelLogoutErrors(t *testing.T) {
	t.Parallel()
	post := func(t *testing.T, h *harness, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.ts.URL+"/auth/oidc/backchannel-logout", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		return res
	}
	token := func(t *testing.T, h *harness) string {
		return url.Values{"logout_token": {h.idp.Sign(t, h.idp.LogoutTokenClaims("", "user-123"))}}.Encode()
	}
	rows := []struct {
		name string
		send func(t *testing.T, h *harness) *http.Response
		// status, code, msg are the answer.
		status    int
		code, msg string
	}{
		{"unreadable form body (auth_handlers.go:350-353)", func(t *testing.T, h *harness) *http.Response {
			return post(t, h, "%zz")
		}, 400, "invalid_request", "unreadable form body"},
		{"the provider is not reachable (auth_handlers.go:361-365)", func(t *testing.T, h *harness) *http.Response {
			body := token(t, h)
			h.idp.Close()
			return post(t, h, body)
		}, 503, "temporarily_unavailable", "the sign-in provider is not reachable"},
		{"the store fails (auth_handlers.go:378-382)", func(t *testing.T, h *harness) *http.Response {
			h.exec("ALTER TABLE oidc_logout_tokens RENAME TO oidc_logout_tokens_gone")
			return post(t, h, token(t, h))
		}, 500, "internal", "logout failed"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			storetest.Run(t, func(t *testing.T, b storetest.Backend) {
				h := newHarness(t, b, config.AuthZitadel, nil)
				r2b3WantError(t, row.send(t, h), row.status, row.code, row.msg)
			})
		})
	}
}
