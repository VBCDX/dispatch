package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/store/storetest"
	"github.com/VBCDX/dispatch/internal/vbcdx"
	"github.com/VBCDX/dispatch/internal/vbcdx/vbcdxtest"
)

func setPath() string { return LinkPrefix + "/orgs/acme/delivery" }

// withOrgRole is member() as sub with that org role.
func withOrgRole(sub, role string) vbcdx.Claims {
	c := as(sub)
	c.Org = &vbcdx.Scope{ID: cpOrg, Role: vbcdxtest.Role(role)}
	return c
}

func deliveryOf(t *testing.T, out map[string]any) string {
	t.Helper()
	d, _ := data(out)["delivery"].(string)
	return d
}

// A principal reads and sets its own delivery setting; an org admin can
// read and set another's; nobody else can.
func TestLinkDeliverySetting(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		bob, owner, admin := withOrgRole("usr_bob", "user"), withOrgRole("usr_olga", "Owner"), withOrgRole("usr_ada", "userAdmin")

		code, out := l.call(t, "GET", setPath(), &bob, nil)
		if code != http.StatusOK || deliveryOf(t, out) != "push" || fmt.Sprint(data(out)["principal"]) != "map[id:usr_bob kind:user]" {
			t.Fatalf("the default: %d %v", code, out)
		}
		code, out = l.call(t, "PUT", setPath(), &bob, map[string]any{"delivery": "pull"})
		if code != http.StatusOK || out["changed"] != true || deliveryOf(t, out) != "pull" {
			t.Fatalf("set pull: %d %v", code, out)
		}
		if code, out = l.call(t, "PUT", setPath(), &bob, map[string]any{"delivery": "pull"}); code != http.StatusOK || out["changed"] != false {
			t.Fatalf("set pull again: %d %v", code, out)
		}
		if _, out = l.call(t, "GET", setPath(), &bob, nil); deliveryOf(t, out) != "pull" {
			t.Fatalf("read back: %v", out)
		}
		// Naming yourself is the same as naming nobody, admin or not.
		if code, out = l.call(t, "PUT", setPath(), &bob, map[string]any{"delivery": "push", "principal": map[string]string{"kind": "user", "id": "usr_bob"}}); code != http.StatusOK || deliveryOf(t, out) != "push" {
			t.Fatalf("set your own by name: %d %v", code, out)
		}

		dee := map[string]string{"kind": "user", "id": "usr_dee"}
		// A member who isn't an org admin can't read or set anyone else's.
		for _, m := range []string{"GET", "PUT"} {
			body := map[string]any{"principal": dee}
			if m == "PUT" {
				body["delivery"] = "pull"
			}
			code, out := l.call(t, m, setPath(), &bob, body)
			if code != http.StatusForbidden || rule(out) != "admin" {
				t.Fatalf("%s another's as a member: %d %v", m, code, out)
			}
		}
		if code, out := l.call(t, "GET", setPath()+"?principal=user:usr_dee", &bob, nil); code != http.StatusForbidden {
			t.Fatalf("GET another's by query as a member: %d %v", code, out)
		}
		// An Owner and a userAdmin can.
		if code, out = l.call(t, "PUT", setPath(), &owner, map[string]any{"delivery": "pull", "principal": dee}); code != http.StatusOK || out["changed"] != true {
			t.Fatalf("an Owner sets dee's: %d %v", code, out)
		}
		if code, out = l.call(t, "GET", setPath()+"?principal=user:usr_dee", &admin, nil); code != http.StatusOK || deliveryOf(t, out) != "pull" {
			t.Fatalf("a userAdmin reads dee's by query: %d %v", code, out)
		}
		if code, out = l.call(t, "GET", setPath(), &admin, map[string]any{"principal": dee}); code != http.StatusOK || deliveryOf(t, out) != "pull" {
			t.Fatalf("a userAdmin reads dee's by body: %d %v", code, out)
		}
		// Setting dee's changed nobody else's.
		if _, out = l.call(t, "GET", setPath(), &bob, nil); deliveryOf(t, out) != "push" {
			t.Fatalf("bob's moved: %v", out)
		}

		for name, row := range map[string]struct {
			method string
			body   any
		}{
			"set: a bad value":        {"PUT", map[string]any{"delivery": "sms"}},
			"set: no value":           {"PUT", map[string]any{}},
			"set: an unknown field":   {"PUT", map[string]any{"delivery": "push", "who": "usr_dee"}},
			"set: a bad kind":         {"PUT", map[string]any{"delivery": "push", "principal": map[string]string{"kind": "team", "id": "t1"}}},
			"set: a bad id":           {"PUT", map[string]any{"delivery": "push", "principal": map[string]string{"kind": "user", "id": "usr dee"}}},
			"get: a delivery field":   {"GET", map[string]any{"delivery": "push"}},
			"get: not an object":      {"GET", []int{1}},
			"set: principal a string": {"PUT", map[string]any{"delivery": "push", "principal": "user:usr_dee"}},
		} {
			if code, out := l.call(t, row.method, setPath(), &owner, row.body); code != http.StatusBadRequest {
				t.Errorf("%s: %d %v", name, code, out)
			}
		}
		if code, out := l.call(t, "GET", setPath()+"?principal=team:t1", &owner, nil); code != http.StatusBadRequest {
			t.Errorf("get: a bad query principal: %d %v", code, out)
		}
		req := httptest.NewRequest("PUT", setPath(), strings.NewReader(`{"delivery":"push"}{"delivery":"pull"}`))
		req.Header.Set(hdrAssertion, l.sig.Assert("dispatch", owner, "req_twice_set", time.Now()))
		rec := httptest.NewRecorder()
		l.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("two objects: %d %s", rec.Code, rec.Body)
		}
	})
}

// The setting routes are org-scoped: an assertion with no org, or no role
// in it, is refused, as is none at all; a store failure is "unavailable".
func TestLinkDeliverySettingRefusals(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		noOrg := as("usr_bob")
		noOrg.Org = nil
		noRole := as("usr_bob")
		noRole.Org = &vbcdx.Scope{ID: cpOrg}
		badOrg := as("usr_bob")
		badOrg.Org = &vbcdx.Scope{ID: "org with space", Role: vbcdxtest.Role("user")}
		for name, row := range map[string]struct {
			c    *vbcdx.Claims
			code int
			rule string
		}{
			"no assertion": {nil, http.StatusUnauthorized, "assertion"},
			"no org":       {&noOrg, http.StatusForbidden, "scope"},
			"a bad org id": {&badOrg, http.StatusForbidden, "scope"},
			"no org role":  {&noRole, http.StatusForbidden, "membership"},
		} {
			for _, m := range []string{"GET", "PUT"} {
				code, out := l.call(t, m, setPath(), row.c, map[string]any{"delivery": "pull"})
				if m == "GET" {
					code, out = l.call(t, m, setPath(), row.c, nil)
				}
				if code != row.code || rule(out) != row.rule {
					t.Errorf("%s %s: %d %v", name, m, code, out)
				}
			}
		}
		// A body over the size cap is refused, never read in part.
		big := withOrgRole("usr_bob", "user")
		req := httptest.NewRequest("PUT", setPath(), strings.NewReader(`{"delivery":"`+strings.Repeat("p", agentMaxHTTPBody)+`"}`))
		req.Header.Set(hdrAssertion, l.sig.Assert("dispatch", big, "req_big", time.Now()))
		rec := httptest.NewRecorder()
		l.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "too large") {
			t.Fatalf("an over-size body: %d %s", rec.Code, rec.Body)
		}
		// A workspace-less assertion is fine here (the route names no workspace).
		wsless := withOrgRole("usr_bob", "user")
		wsless.Ws = nil
		if code, out := l.call(t, "GET", setPath(), &wsless, nil); code != http.StatusOK {
			t.Fatalf("no workspace scope: %d %v", code, out)
		}
		if _, err := l.h.st.DB().Exec(`DROP TABLE delivery_settings`); err != nil {
			t.Fatal(err)
		}
		bob := withOrgRole("usr_bob", "user")
		for _, m := range []string{"GET", "PUT"} {
			body := any(nil)
			if m == "PUT" {
				body = map[string]any{"delivery": "pull"}
			}
			code, out := l.call(t, m, setPath(), &bob, body)
			if e, _ := out["error"].(map[string]any); code != http.StatusServiceUnavailable || e["code"] != "unavailable" {
				t.Errorf("%s, store failing: %d %v", m, code, out)
			}
		}
	})
}
