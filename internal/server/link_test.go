package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/config"
	"github.com/VBCDX/dispatch/internal/store"
	"github.com/VBCDX/dispatch/internal/store/storetest"
	"github.com/VBCDX/dispatch/internal/vbcdx"
	"github.com/VBCDX/dispatch/internal/vbcdx/vbcdxtest"
)

// The control plane's ids in these tests, as vbcdx-control mints them.
const (
	cpOrg = "org_cp7xk2"
	cpWS  = "ws_cp9q4m"
)

type linkT struct {
	h       *harness
	sig     *vbcdxtest.Signer
	handler http.Handler
	jti     atomic.Int64
	fetches atomic.Int64
}

// testReader may read every workspace-wide message.
var testReader = store.Recipient{Kind: "user", ID: "u_reader"}

func newLinkT(t *testing.T, b storetest.Backend) *linkT {
	t.Helper()
	h := seededHarness(t, b)
	h.runArchiver()
	l := &linkT{h: h, sig: vbcdxtest.NewSigner("k1")}
	refresh := func(context.Context) ([]byte, error) {
		l.fetches.Add(1)
		return l.sig.JWKS(), nil
	}
	l.handler = h.srv.LinkHandler(vbcdx.NewVerifier("dispatch", l.sig.JWKS(), time.Now().Unix()), refresh)
	return l
}

func member() vbcdx.Claims {
	return vbcdx.Claims{
		Sub: "usr_alex", Kind: "user", Sidecar: "sc_pve9",
		Org: &vbcdx.Scope{ID: cpOrg, Role: vbcdxtest.Role("Owner")},
		Ws:  &vbcdx.Scope{ID: cpWS, Role: vbcdxtest.Role("member")},
	}
}

// call sends one request as vbcdx-control would, with an assertion for c
// (or none, when c is nil), and decodes the reply.
func (l *linkT) call(t *testing.T, method, path string, c *vbcdx.Claims, body any) (int, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	if c != nil {
		req.Header.Set(hdrAssertion, l.sig.Assert("dispatch", *c, fmt.Sprint("req_", l.jti.Add(1)), time.Now()))
	}
	rec := httptest.NewRecorder()
	l.handler.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// data is a success envelope's data (nil for an error).
func data(env map[string]any) map[string]any {
	d, _ := env["data"].(map[string]any)
	return d
}

// rule is an error envelope's rule ("" when none).
func rule(env map[string]any) string {
	e, _ := env["error"].(map[string]any)
	r, _ := e["rule"].(string)
	return r
}

func msgsPath(org, ws string) string {
	return LinkPrefix + "/orgs/" + org + "/workspaces/" + ws + "/messages"
}

// A member sends through the link and reads back with a cursor; the rows
// are the control plane's ids, and the author is the claims' user.
func TestLinkSendAndListAsAControlPlaneUser(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		c := member()
		// The path may carry a slug: only the claims say where.
		p := msgsPath("acme", "general")
		var seqs []uint64
		for i, body := range []string{"one", "two", "three"} {
			code, out := l.call(t, "POST", p, &c, map[string]any{"body": body})
			if code != http.StatusCreated {
				t.Fatalf("send %d: %d %v", i, code, out)
			}
			m := data(out)["message"].(map[string]any)
			if m["org_id"] != cpOrg || m["workspace_id"] != cpWS || m["body"] != body {
				t.Fatalf("message %v", m)
			}
			a := m["author"].(map[string]any)
			if a["kind"] != "user" || a["id"] != "usr_alex" {
				t.Fatalf("author %v", a)
			}
			seqs = append(seqs, uint64(data(out)["seq"].(float64)))
		}
		code, out := l.call(t, "GET", p, &c, nil)
		if code != http.StatusOK {
			t.Fatalf("list: %d %v", code, out)
		}
		items := data(out)["items"].([]any)
		if len(items) != 3 || uint64(data(out)["next"].(float64)) != seqs[2] {
			t.Fatalf("list %v", out)
		}
		for i, it := range items {
			m := it.(map[string]any)
			if uint64(m["seq"].(float64)) != seqs[i] || m["message"].(map[string]any)["body"] != []string{"one", "two", "three"}[i] {
				t.Fatalf("item %d: %v", i, m)
			}
		}
		// After a cursor, with a limit; then nothing new.
		code, out = l.call(t, "GET", p+fmt.Sprintf("?after=%d&limit=1", seqs[0]), &c, nil)
		if code != http.StatusOK || len(data(out)["items"].([]any)) != 1 || uint64(data(out)["next"].(float64)) != seqs[1] {
			t.Fatalf("paged: %d %v", code, out)
		}
		code, out = l.call(t, "GET", p+fmt.Sprintf("?after=%d", seqs[2]), &c, nil)
		if code != http.StatusOK || len(data(out)["items"].([]any)) != 0 || uint64(data(out)["next"].(float64)) != seqs[2] {
			t.Fatalf("caught up: %d %v", code, out)
		}
		// Another workspace's messages never show here.
		other := member()
		other.Ws = &vbcdx.Scope{ID: "ws_cpother", Role: vbcdxtest.Role("member")}
		if code, out := l.call(t, "POST", p, &other, map[string]any{"body": "elsewhere"}); code != http.StatusCreated {
			t.Fatalf("%d %v", code, out)
		}
		_, out = l.call(t, "GET", p+fmt.Sprintf("?after=%d", seqs[2]), &c, nil)
		if n := len(data(out)["items"].([]any)); n != 0 {
			t.Fatalf("another workspace leaked: %v", out)
		}
		// The rows exist as the control plane's, and the archive gets the
		// messages.
		deadline := time.Now().Add(wsEventWait)
		for {
			ms, err := l.h.st.ListMessages(context.Background(), cpOrg, cpWS, store.MessageFilter{Viewer: testReader, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			if len(ms) == 3 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("archived %d of 3", len(ms))
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}

func TestLinkRefusals(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		p := msgsPath(cpOrg, cpWS)
		send := map[string]any{"body": "x"}
		edit := func(f func(c *vbcdx.Claims)) *vbcdx.Claims {
			c := member()
			f(&c)
			return &c
		}
		for name, tc := range map[string]struct {
			c    *vbcdx.Claims
			code int
			rule string
		}{
			"no assertion":   {nil, http.StatusUnauthorized, "assertion"},
			"another kind":   {edit(func(c *vbcdx.Claims) { c.Kind = "listener" }), http.StatusForbidden, "kind"},
			"no org":         {edit(func(c *vbcdx.Claims) { c.Org = nil }), http.StatusForbidden, "scope"},
			"no workspace":   {edit(func(c *vbcdx.Claims) { c.Ws = nil }), http.StatusForbidden, "scope"},
			"an empty ws id": {edit(func(c *vbcdx.Claims) { c.Ws.ID = "" }), http.StatusForbidden, "scope"},
			"a bad ws id":    {edit(func(c *vbcdx.Claims) { c.Ws.ID = "ws.x>y" }), http.StatusForbidden, "scope"},
			"not a member":   {edit(func(c *vbcdx.Claims) { c.Ws.Role = nil }), http.StatusForbidden, "membership"},
			"a Dispatch org": {edit(func(c *vbcdx.Claims) { c.Org.ID = "org_acme"; c.Ws.ID = "ws_new" }), http.StatusForbidden, "linked"},
			"a Dispatch ws":  {edit(func(c *vbcdx.Claims) { c.Ws.ID = relWS }), http.StatusForbidden, "linked"},
		} {
			for _, method := range []string{"POST", "GET"} {
				code, out := l.call(t, method, p, tc.c, send)
				if code != tc.code || rule(out) != tc.rule {
					t.Errorf("%s %s: %d %v, want %d rule %s", name, method, code, out, tc.code, tc.rule)
				}
			}
		}
		// An unknown kind is refused on the write path too, by the gate
		// authMember shares with the reads: the table's "another kind" row
		// above covers this path and the read, so nothing here is agent-only.

		// Nothing above created a row or a message for a refused caller.
		for _, ws := range []string{cpWS, "ws_new", relWS} {
			got, err := l.h.srv.hub.History(context.Background(), ws, 0, 200)
			if err != nil || len(got) != 0 {
				t.Fatalf("%s: a refused send reached the stream: %v %v", ws, got, err)
			}
		}

		// A replayed assertion: the first passes, the copy is refused.
		req := func(a string) int {
			r := httptest.NewRequest("POST", p, strings.NewReader(`{"body":"once"}`))
			r.Header.Set(hdrAssertion, a)
			r.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			l.handler.ServeHTTP(rec, r)
			return rec.Code
		}
		a := l.sig.Assert("dispatch", member(), "req_once", time.Now())
		if got := req(a); got != http.StatusCreated {
			t.Fatal(got)
		}
		if got := req(a); got != http.StatusUnauthorized {
			t.Fatalf("replay: %d", got)
		}
		// keyhole's assertion, and one from a key the control plane never
		// published (after one refresh, refused).
		if got := req(l.sig.Assert("keyhole", member(), "req_kh", time.Now())); got != http.StatusUnauthorized {
			t.Fatalf("keyhole audience: %d", got)
		}
		before := l.fetches.Load()
		if got := req(vbcdxtest.NewSigner("rogue").Assert("dispatch", member(), "req_rogue", time.Now())); got != http.StatusUnauthorized {
			t.Fatalf("rogue key: %d", got)
		}
		if l.fetches.Load() != before+1 {
			t.Fatalf("an unknown kid refreshes once: %d", l.fetches.Load()-before)
		}

		// Bad inputs.
		c := member()
		for q, want := range map[string]int{"?after=-1": 400, "?after=x": 400, "?limit=0": 400, "?limit=201": 400, "?limit=200": 200} {
			if code, out := l.call(t, "GET", p+q, &c, nil); code != want {
				t.Errorf("%s: %d %v", q, code, out)
			}
		}
		if code, out := l.call(t, "POST", p, &c, map[string]any{"body": ""}); code != http.StatusBadRequest {
			t.Errorf("empty body: %d %v", code, out)
		}
		if code, _ := l.call(t, "GET", LinkPrefix+"/orgs/a/agents", &c, nil); code != http.StatusNotFound {
			t.Errorf("unknown route: %d", code)
		}
	})
}

// An agent's read boundary: its own workspace's messages, its own delivery and
// an ack, only when the control plane gave it a workspace role there. The
// refusals are the ones a person gets from the same authorize: no role is
// `membership`, an unlinked workspace is `linked`. An agent's send is
// TestLinkAgentSend, which carries the same two refusals.
func TestLinkAgentReadBoundary(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		agent := func() vbcdx.Claims {
			return vbcdx.Claims{
				Sub: "ag_builder", Kind: "agent",
				Org: &vbcdx.Scope{ID: cpOrg},
				Ws:  &vbcdx.Scope{ID: cpWS, Role: vbcdxtest.Role("member")},
			}
		}
		deliveries := func(ws string) string { return LinkPrefix + "/orgs/" + cpOrg + "/workspaces/" + ws + "/deliveries" }
		// The three reads, on ws, as the caller's claims say.
		reads := func(ws string) []struct{ method, path string } {
			return []struct{ method, path string }{
				{"GET", msgsPath(cpOrg, ws)},
				{"GET", deliveries(ws)},
				{"POST", deliveries(ws) + "/dlv_x/ack"},
			}
		}

		// Two workspaces with one workspace-wide message each, and a message in
		// the agent's workspace addressed to the agent.
		user := member()
		elsewhere := member()
		elsewhere.Ws = &vbcdx.Scope{ID: "ws_cpother", Role: vbcdxtest.Role("member")}
		send := func(ws string, c *vbcdx.Claims, body any) {
			t.Helper()
			if code, out := l.call(t, "POST", msgsPath(cpOrg, ws), c, body); code != http.StatusCreated {
				t.Fatalf("send to %s: %d %v", ws, code, out)
			}
		}
		send(cpWS, &user, map[string]any{"body": "ours"})
		send(cpWS, &user, map[string]any{"body": "for the agent",
			"to": []map[string]string{{"kind": "agent", "id": "ag_builder"}}})
		send("ws_cpother", &elsewhere, map[string]any{"body": "theirs"})

		t.Run("own workspace, not another", func(t *testing.T) {
			c := agent()
			code, out := l.call(t, "GET", msgsPath(cpOrg, cpWS), &c, nil)
			if code != http.StatusOK || !slices.Equal(linkItems(t, out), []string{"ours", "for the agent"}) {
				t.Fatalf("messages: %d %v", code, out)
			}
			// The other workspace is one it also has a role in; its stream is
			// that workspace's, and this claim never widens it.
			other := agent()
			other.Ws = &vbcdx.Scope{ID: "ws_cpother", Role: vbcdxtest.Role("member")}
			code, out = l.call(t, "GET", msgsPath(cpOrg, "ws_cpother"), &other, nil)
			if code != http.StatusOK || !slices.Equal(linkItems(t, out), []string{"theirs"}) {
				t.Fatalf("the other workspace: %d %v", code, out)
			}
			// Its own pending delivery, then the ack.
			var items []any
			deadline := time.Now().Add(wsEventWait)
			for {
				code, out = l.call(t, "GET", deliveries(cpWS), &c, nil)
				if code != http.StatusOK {
					t.Fatalf("deliveries: %d %v", code, out)
				}
				items = data(out)["items"].([]any)
				if len(items) == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("deliveries: %d %v", len(items), out)
				}
				time.Sleep(20 * time.Millisecond)
			}
			it := items[0].(map[string]any)
			if it["state"] != "pending" {
				t.Fatalf("delivery %v", it)
			}
			code, out = l.call(t, "POST", deliveries(cpWS)+"/"+it["delivery_id"].(string)+"/ack", &c, nil)
			if code != http.StatusOK || out["changed"] != true || data(out)["delivery"].(map[string]any)["state"] != "acked" {
				t.Fatalf("ack: %d %v", code, out)
			}
		})

		t.Run("no workspace role", func(t *testing.T) {
			c := agent()
			c.Ws.Role = nil
			for _, p := range reads(cpWS) {
				code, out := l.call(t, p.method, p.path, &c, nil)
				if code != http.StatusForbidden || rule(out) != "membership" {
					t.Fatalf("%s %s: %d %v", p.method, p.path, code, out)
				}
			}
		})

		t.Run("unlinked workspace", func(t *testing.T) {
			c := agent()
			c.Ws.ID = relWS
			for _, p := range reads(relWS) {
				code, out := l.call(t, p.method, p.path, &c, nil)
				if code != http.StatusForbidden || rule(out) != "linked" {
					t.Fatalf("%s %s: %d %v", p.method, p.path, code, out)
				}
			}
		})

	})
}

// An agent sends into a workspace as itself: the author is the assertion's
// agent, not a user, and the row lands on the same stream the person reads.
// The membership check is the one the person path uses - the same authorize -
// so the refusals are its two, `membership` for no workspace role and `linked`
// for a workspace the control plane has not linked; an unknown kind is still
// `kind`, because the send gate admits agents, not everything.
func TestLinkAgentSend(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		agent := func() vbcdx.Claims {
			return vbcdx.Claims{
				Sub: "ag_builder", Kind: "agent",
				Org: &vbcdx.Scope{ID: cpOrg},
				Ws:  &vbcdx.Scope{ID: cpWS, Role: vbcdxtest.Role("member")},
			}
		}

		t.Run("member posts as itself", func(t *testing.T) {
			c := agent()
			code, out := l.call(t, "POST", msgsPath(cpOrg, cpWS), &c, map[string]any{"body": "the build is green"})
			if code != http.StatusCreated {
				t.Fatalf("an agent send: %d %v", code, out)
			}
			m, _ := data(out)["message"].(map[string]any)
			author, _ := m["author"].(map[string]any)
			if author["kind"] != "agent" || author["id"] != "ag_builder" || author["label"] != "ag_builder" {
				t.Fatalf("author: %v", author)
			}
			// The person's read is the agent's row: one workspace stream, and
			// the label never turns the agent into a human.
			user := member()
			if code, out := l.call(t, "GET", msgsPath(cpOrg, cpWS), &user, nil); code != http.StatusOK ||
				!slices.Equal(linkItems(t, out), []string{"the build is green"}) {
				t.Fatalf("the person's read: %d %v", code, out)
			}
		})

		refusals := []struct {
			name string
			edit func(*vbcdx.Claims)
			want string
		}{
			{"no workspace role", func(c *vbcdx.Claims) { c.Ws.Role = nil }, "membership"},
			{"unlinked workspace", func(c *vbcdx.Claims) { c.Ws.ID = relWS }, "linked"},
			{"another kind", func(c *vbcdx.Claims) { c.Kind = "listener" }, "kind"},
		}
		for _, tc := range refusals {
			t.Run(tc.name, func(t *testing.T) {
				c := agent()
				tc.edit(&c)
				code, out := l.call(t, "POST", msgsPath(cpOrg, cpWS), &c, map[string]any{"body": "refused"})
				if code != http.StatusForbidden || rule(out) != tc.want {
					t.Fatalf("%s: %d %v", tc.name, code, out)
				}
			})
		}

		// A call with no assertion is still unauthenticated, and none of the
		// refusals left a row.
		if code, out := l.call(t, "GET", msgsPath(cpOrg, cpWS), nil, nil); code != http.StatusUnauthorized {
			t.Fatalf("no assertion: %d %v", code, out)
		}
		c := agent()
		code, out := l.call(t, "GET", msgsPath(cpOrg, cpWS), &c, nil)
		if code != http.StatusOK || !slices.Equal(linkItems(t, out), []string{"the build is green"}) {
			t.Fatalf("after the refusals: %d %v", code, out)
		}
	})
}

// The org delivery pointer is the control plane's own operation, not an
// agent's: an agent is refused on both routes with `kind`. This is the guard
// that fails if the send gate is widened in verify, which every org-scoped
// route shares, instead of on the workspace routes.
func TestLinkDeliveryPointerStaysUsersOnly(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		base := LinkPrefix + "/orgs/" + cpOrg + "/delivery"
		// Every org role an agent could be given, including one a bug might
		// hand it: the pointer is refused on kind before the admin check, so
		// even an "Owner" claim never reaches it.
		for _, role := range []*string{nil, vbcdxtest.Role("agent"), vbcdxtest.Role("Owner")} {
			c := vbcdx.Claims{
				Sub: "ag_builder", Kind: "agent",
				Org: &vbcdx.Scope{ID: cpOrg, Role: role},
				Ws:  &vbcdx.Scope{ID: cpWS, Role: vbcdxtest.Role("member")},
			}
			if code, out := l.call(t, "GET", base, &c, nil); code != http.StatusForbidden || rule(out) != "kind" {
				t.Fatalf("agent GET delivery (org role %v): %d %v", role, code, out)
			}
			if code, out := l.call(t, "PUT", base, &c, map[string]any{"delivery": "pull"}); code != http.StatusForbidden || rule(out) != "kind" {
				t.Fatalf("agent PUT delivery (org role %v): %d %v", role, code, out)
			}
		}
	})
}

// A workspace id the control plane uses can't be adopted when Dispatch's
// own row has it, and a control-plane workspace can't move orgs.
func TestEnsureLinkedWorkspace(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		ctx, now := context.Background(), time.Now()
		if err := h.st.EnsureLinkedWorkspace(ctx, cpOrg, cpWS, now); err != nil {
			t.Fatal(err)
		}
		if err := h.st.EnsureLinkedWorkspace(ctx, cpOrg, cpWS, now); err != nil {
			t.Fatalf("again: %v", err)
		}
		for name, ids := range map[string][2]string{
			"a Dispatch org":                    {"org_acme", "ws_fresh"},
			"a Dispatch workspace":              {cpOrg, relWS},
			"a linked workspace in another org": {"org_cpother", cpWS},
		} {
			if err := h.st.EnsureLinkedWorkspace(ctx, ids[0], ids[1], now); !errors.Is(err, store.ErrNotLinked) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
}

// In control-plane mode Dispatch's own agent surface answers 404: agents come
// through the control plane only.
func TestControlPlaneModeTurnsTheAgentSurfaceOff(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		on := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(on, httptest.NewRequest("GET", "/agent/v1/me", nil))
		if on.Code != http.StatusUnauthorized {
			t.Fatalf("standalone /agent/v1/me: %d", on.Code)
		}
		h.cfg.Link = &config.Link{Addr: "127.0.0.1:0", ControlURL: &url.URL{Scheme: "https", Host: "cp:8443"}}
		// Every one of these routes is absent rather than switched off, so
		// it answers exactly as an unknown path does: same code, same body.
		unknown := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(unknown, httptest.NewRequest("GET", "/api/v1/no-such-path", nil))
		if unknown.Code != http.StatusNotFound {
			t.Fatalf("an unknown path: %d", unknown.Code)
		}
		for _, r := range []*http.Request{
			httptest.NewRequest("GET", "/agent/v1/me", nil),
			httptest.NewRequest("GET", "/agent/v1/ws", nil),
			httptest.NewRequest("POST", "/agent/v1/messages", strings.NewReader(`{"body":"x"}`)),
			// The console's agent-token surface is off too: the control
			// plane issues agent identities in control-plane mode.
			httptest.NewRequest("POST", "/api/v1/orgs/org_acme/workspaces/ws_rel/agents", strings.NewReader(`{}`)),
			httptest.NewRequest("POST", "/api/v1/orgs/org_acme/workspaces/ws_rel/agents/ag_builder/token/rotate", nil),
			httptest.NewRequest("POST", "/api/v1/orgs/org_acme/workspaces/ws_rel/agents/ag_builder/token/revoke", nil),
			httptest.NewRequest("POST", "/api/v1/orgs/org_acme/agents/ag_builder/token/rotate", nil),
			httptest.NewRequest("POST", "/api/v1/orgs/org_acme/agents/ag_builder/revoke", nil),
		} {
			rec := httptest.NewRecorder()
			h.srv.Handler().ServeHTTP(rec, r)
			if rec.Code != http.StatusNotFound {
				t.Errorf("control-plane mode %s %s: %d", r.Method, r.URL.Path, rec.Code)
			}
			if rec.Body.String() != unknown.Body.String() {
				t.Errorf("control-plane mode %s %s: body %q, want the unknown-route body %q",
					r.Method, r.URL.Path, rec.Body.String(), unknown.Body.String())
			}
		}
	})
}

// Every reply is an op envelope (vbcdx-control passes it to the CLI
// unchanged), and a GET's fields come from a JSON body when there is one.
func TestLinkSpeaksTheEnvelope(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		p := msgsPath(cpOrg, cpWS)
		c := member()
		do := func(method, path, body string, cl *vbcdx.Claims) (int, map[string]any) {
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Vbcdx-Request-Id", "req_fromcontrol")
			if cl != nil {
				req.Header.Set(hdrAssertion, l.sig.Assert("dispatch", *cl, fmt.Sprint("e_", l.jti.Add(1)), time.Now()))
			}
			rec := httptest.NewRecorder()
			l.handler.ServeHTTP(rec, req)
			var out map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("%s %s: not JSON: %s", method, path, rec.Body.String())
			}
			return rec.Code, out
		}
		code, out := do("POST", p, `{"body":"one"}`, &c)
		if code != http.StatusCreated || out["ok"] != true || out["op"] != "dispatch.messages.send" || out["changed"] != true {
			t.Fatalf("send: %d %v", code, out)
		}
		if w, ok := out["warnings"].([]any); !ok || len(w) != 0 {
			t.Fatalf("warnings: %v", out)
		}
		first := uint64(data(out)["seq"].(float64))
		do("POST", p, `{"body":"two"}`, &c)
		code, out = do("GET", p, "", &c)
		if code != http.StatusOK || out["ok"] != true || out["op"] != "dispatch.messages.list" || out["changed"] != false || len(data(out)["items"].([]any)) != 2 {
			t.Fatalf("list: %d %v", code, out)
		}
		// The cursor from a JSON body (the CLI's way), and from the query.
		for name, req := range map[string][2]string{
			"body":  {p, fmt.Sprintf(`{"after":%d}`, first)},
			"query": {p + fmt.Sprintf("?after=%d", first), ""},
		} {
			code, out = do("GET", req[0], req[1], &c)
			if code != http.StatusOK || len(data(out)["items"].([]any)) != 1 {
				t.Fatalf("%s cursor: %d %v", name, code, out)
			}
		}
		// A body wins over the query.
		code, out = do("GET", p+"?after=999999", `{"limit":1}`, &c)
		if code != http.StatusOK || len(data(out)["items"].([]any)) != 1 {
			t.Fatalf("body over query: %d %v", code, out)
		}
		// Errors: the envelope code, exit, rule and the forwarded request id.
		nm := member()
		nm.Ws.Role = nil
		for name, tc := range map[string]struct {
			method, path, body string
			cl                 *vbcdx.Claims
			status             int
			code               string
			exit               float64
			rule               any
		}{
			"no assertion":               {"GET", p, "", nil, 401, "unauthenticated", 3, "assertion"},
			"not a member":               {"POST", p, `{"body":"x"}`, &nm, 403, "forbidden", 7, "membership"},
			"an empty body":              {"POST", p, `{"body":""}`, &c, 400, "usage", 2, nil},
			"a bad body cursor":          {"GET", p, `{"after":-1}`, &c, 400, "usage", 2, nil},
			"an unknown field":           {"GET", p, `{"since":1}`, &c, 400, "usage", 2, nil},
			"a limit too large":          {"GET", p, `{"limit":201}`, &c, 400, "usage", 2, nil},
			"a bad query cursor":         {"GET", p + "?after=x", "", &c, 400, "usage", 2, nil},
			"no such route":              {"GET", LinkPrefix + "/x", "", &c, 404, "not_found", 8, nil},
			"the largest cursor (body)":  {"GET", p, `{"after":18446744073709551615}`, &c, 400, "usage", 2, nil},
			"the largest cursor (query)": {"GET", p + "?after=18446744073709551615", "", &c, 400, "usage", 2, nil},
			"data after the body":        {"GET", p, `{"after":1} {"limit":2}`, &c, 400, "usage", 2, nil},
		} {
			code, out := do(tc.method, tc.path, tc.body, tc.cl)
			e, _ := out["error"].(map[string]any)
			if code != tc.status || out["ok"] != false || e["code"] != tc.code || e["exit"] != tc.exit || e["rule"] != tc.rule || e["request_id"] != "req_fromcontrol" {
				t.Errorf("%s: %d %v", name, code, out)
			}
			if _, ok := e["message"].(string); !ok {
				t.Errorf("%s: no message: %v", name, out)
			}
		}
	})
}

// The unavailable/9 and internal/6 mappings. Dispatch's
// own store failing is internal; its stream failing, or the control
// plane's keys being unreachable, is unavailable (the caller may retry).
func TestLinkUnavailableAndInternal(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		check := func(t *testing.T, name string, code int, out map[string]any, status int, ec string, exit float64) {
			t.Helper()
			e, _ := out["error"].(map[string]any)
			if code != status || out["ok"] != false || e["code"] != ec || e["exit"] != exit {
				t.Errorf("%s: %d %v", name, code, out)
			}
		}
		// The stream is down (the shadow rows already exist).
		l := newLinkT(t, b)
		c := member()
		p := msgsPath(cpOrg, cpWS)
		if code, out := l.call(t, "POST", p, &c, map[string]any{"body": "up"}); code != http.StatusCreated {
			t.Fatalf("%d %v", code, out)
		}
		l.h.srv.bus.Close()
		code, out := l.call(t, "POST", p, &c, map[string]any{"body": "down"})
		check(t, "send, stream down", code, out, 503, "unavailable", 9)
		code, out = l.call(t, "GET", p, &c, nil)
		check(t, "list, stream down", code, out, 503, "unavailable", 9)

		// Dispatch's own store is down.
		l2 := newLinkT(t, b)
		if err := l2.h.st.Close(); err != nil {
			t.Fatal(err)
		}
		code, out = l2.call(t, "GET", p, &c, nil)
		check(t, "store down", code, out, 500, "internal", 6)

		// The control plane's keys can't be fetched for an unknown kid.
		l3 := newLinkT(t, b)
		l3.handler = l3.h.srv.LinkHandler(vbcdx.NewVerifier("dispatch", nil, time.Now().Unix()), func(context.Context) ([]byte, error) {
			return nil, errors.New("control plane down")
		})
		code, out = l3.call(t, "GET", p, &c, nil)
		check(t, "keys unreachable", code, out, 503, "unavailable", 9)
	})
}
