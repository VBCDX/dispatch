package server

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/messaging"
	"github.com/VBCDX/dispatch/internal/store/storetest"
	"github.com/VBCDX/dispatch/internal/vbcdx"
)

// as is member() signed in as user sub.
func as(sub string) vbcdx.Claims {
	c := member()
	c.Sub = sub
	return c
}

func delivPath() string {
	return LinkPrefix + "/orgs/acme/workspaces/general/deliveries"
}

// linkItems is a list reply's messages, by body.
func linkItems(t *testing.T, out map[string]any) []string {
	t.Helper()
	var bodies []string
	for _, it := range data(out)["items"].([]any) {
		bodies = append(bodies, it.(map[string]any)["message"].(map[string]any)["body"].(string))
	}
	return bodies
}

func sendTo(t *testing.T, l *linkT, from string, body any) map[string]any {
	t.Helper()
	c := as(from)
	code, out := l.call(t, "POST", msgsPath("acme", "general"), &c, body)
	if code != http.StatusCreated {
		t.Fatalf("send as %s: %d %v", from, code, out)
	}
	return data(out)["message"].(map[string]any)
}

// A targeted message on the link: its author and recipients read it, in
// the list, to=me and id=; another member of the workspace never does, and
// can't tell it from a message that doesn't exist.
func TestLinkTargetedMessages(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		sendTo(t, l, "usr_alex", map[string]any{"body": "for everyone"})
		secret := sendTo(t, l, "usr_alex", map[string]any{"body": "for bob", "to": []map[string]string{{"kind": "user", "id": "usr_bob"}, {"kind": "agent", "id": "usr_alex"}}})
		to := secret["to"].([]any)
		if len(to) != 2 || to[0].(map[string]any)["id"] != "usr_bob" {
			t.Fatalf("the reply's to = %v", secret["to"])
		}

		list := func(sub, query string) []string {
			c := as(sub)
			code, out := l.call(t, "GET", msgsPath("acme", "general")+query, &c, nil)
			if code != http.StatusOK {
				t.Fatalf("list as %s %s: %d %v", sub, query, code, out)
			}
			return linkItems(t, out)
		}
		for _, row := range []struct {
			sub, query, want string
		}{
			{"usr_alex", "", "for everyone|for bob"},
			{"usr_bob", "", "for everyone|for bob"},
			{"usr_carol", "", "for everyone"},
			{"usr_bob", "?to=me", "for bob"},
			{"usr_alex", "?to=me", ""}, // its author; an agent with its id is a recipient, not this user
			{"usr_carol", "?to=me", ""},
		} {
			if got := strings.Join(list(row.sub, row.query), "|"); got != row.want {
				t.Errorf("%s %q sees %q, want %q", row.sub, row.query, got, row.want)
			}
		}
		// The JSON-body form of to_me, as the CLI sends a GET's fields.
		bob := as("usr_bob")
		if code, out := l.call(t, "GET", msgsPath("acme", "general"), &bob, map[string]any{"to_me": true}); code != http.StatusOK || strings.Join(linkItems(t, out), "|") != "for bob" {
			t.Fatalf("to_me body: %d %v", code, out)
		}

		// id=: the recipient reads it; another member gets the very same
		// answer as for an id that was never sent.
		id := secret["id"].(string)
		if code, out := l.call(t, "GET", msgsPath("acme", "general")+"?id="+id, &bob, nil); code != http.StatusOK || strings.Join(linkItems(t, out), "") != "for bob" {
			t.Fatalf("id as bob: %d %v", code, out)
		}
		carol := as("usr_carol")
		code, hidden := l.call(t, "GET", msgsPath("acme", "general")+"?id="+id, &carol, nil)
		code2, missing := l.call(t, "GET", msgsPath("acme", "general")+"?id=msg_neverwas", &carol, nil)
		if code != http.StatusNotFound || code2 != http.StatusNotFound || fmt.Sprint(hidden["error"]) != fmt.Sprint(missing["error"]) {
			t.Fatalf("hidden %d %v vs missing %d %v", code, hidden, code2, missing)
		}
		if strings.Contains(fmt.Sprint(hidden), "for bob") || strings.Contains(fmt.Sprint(hidden), id) {
			t.Fatalf("the refusal repeats the message: %v", hidden)
		}
		if code, out := l.call(t, "GET", msgsPath("acme", "general")+"?to=you", &bob, nil); code != http.StatusBadRequest {
			t.Fatalf("to=you: %d %v", code, out)
		}
	})
}

// Replies in a targeted thread keep its audience: a member outside it
// can't reply (the same 404 as a missing root), a reply can't carry its
// own to, and a recipient's reply reaches the root's author too.
func TestLinkTargetedThreads(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		root := sendTo(t, l, "usr_alex", map[string]any{"body": "root", "to": []map[string]string{{"kind": "user", "id": "usr_bob"}}})
		rootID := root["id"].(string)

		carol := as("usr_carol")
		code, hidden := l.call(t, "POST", msgsPath("acme", "general"), &carol, map[string]any{"body": "me too", "thread_id": rootID})
		code2, missing := l.call(t, "POST", msgsPath("acme", "general"), &carol, map[string]any{"body": "me too", "thread_id": "msg_neverwas"})
		if code != http.StatusNotFound || code != code2 || fmt.Sprint(hidden["error"]) != fmt.Sprint(missing["error"]) {
			t.Fatalf("an outsider's reply: %d %v; to a missing root: %d %v", code, hidden, code2, missing)
		}

		bob := as("usr_bob")
		code, out := l.call(t, "POST", msgsPath("acme", "general"), &bob,
			map[string]any{"body": "wider", "thread_id": rootID, "to": []map[string]string{{"kind": "user", "id": "usr_carol"}}})
		if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out), messaging.ErrReplyTo.Error()) {
			t.Fatalf("a reply with to: %d %v", code, out)
		}

		reply := sendTo(t, l, "usr_bob", map[string]any{"body": "reply", "thread_id": rootID})
		got := fmt.Sprint(reply["to"])
		if !strings.Contains(got, "usr_alex") || !strings.Contains(got, "usr_bob") || strings.Contains(got, "usr_carol") {
			t.Fatalf("the reply's audience = %v, want the root's author and recipients", reply["to"])
		}
		alex := as("usr_alex")
		_, out = l.call(t, "GET", msgsPath("acme", "general")+"?to=me", &alex, nil)
		if strings.Join(linkItems(t, out), "|") != "reply" {
			t.Fatalf("alex's inbox = %v", out)
		}
		_, out = l.call(t, "GET", msgsPath("acme", "general"), &carol, nil)
		if n := len(data(out)["items"].([]any)); n != 0 {
			t.Fatalf("carol sees %v", out)
		}
	})
}

func TestLinkRefusesABadTo(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		many := make([]map[string]string, messaging.MaxRecipients+1)
		for i := range many {
			many[i] = map[string]string{"kind": "user", "id": fmt.Sprintf("usr_%d", i)}
		}
		c := member()
		for name, to := range map[string]any{
			"empty":        []any{},
			"too many":     many,
			"bad kind":     []map[string]string{{"kind": "listener", "id": "lsn_1"}},
			"no kind":      []map[string]string{{"id": "usr_bob"}},
			"bad id":       []map[string]string{{"kind": "user", "id": "usr bob"}},
			"empty id":     []map[string]string{{"kind": "user", "id": ""}},
			"not a list":   "usr_bob",
			"wrong fields": []map[string]string{{"user": "usr_bob"}},
		} {
			code, out := l.call(t, "POST", msgsPath("acme", "general"), &c, map[string]any{"body": "x", "to": to})
			if code != http.StatusBadRequest {
				t.Errorf("%s: %d %v", name, code, out)
			}
		}
		// Exactly MaxRecipients, with a duplicate dropped, is fine.
		ok := append(many[:messaging.MaxRecipients:messaging.MaxRecipients], many[0])
		code, out := l.call(t, "POST", msgsPath("acme", "general"), &c, map[string]any{"body": "x", "to": ok})
		if code != http.StatusCreated || len(data(out)["message"].(map[string]any)["to"].([]any)) != messaging.MaxRecipients {
			t.Fatalf("32 + a duplicate: %d %v", code, out)
		}
	})
}

// waitDeliveries polls until sub has n pending deliveries (the archiver
// writes them).
func waitDeliveries(t *testing.T, l *linkT, sub string, n int) []any {
	t.Helper()
	c := as(sub)
	deadline := time.Now().Add(wsEventWait)
	for {
		code, out := l.call(t, "GET", delivPath(), &c, nil)
		if code != http.StatusOK {
			t.Fatalf("deliveries as %s: %d %v", sub, code, out)
		}
		items := data(out)["items"].([]any)
		if len(items) == n {
			return items
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s has %d pending deliveries, want %d", sub, len(items), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Pull: each recipient lists its own pending deliveries as pointers only,
// acks them (once), and nobody else can see or ack them.
func TestLinkDeliveries(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		sendTo(t, l, "usr_alex", map[string]any{"body": "everyone"})
		m := sendTo(t, l, "usr_alex", map[string]any{"body": "the secret body", "to": []map[string]string{
			{"kind": "user", "id": "usr_bob"}, {"kind": "user", "id": "usr_dee"}}})
		items := waitDeliveries(t, l, "usr_bob", 1)
		waitDeliveries(t, l, "usr_dee", 1)
		waitDeliveries(t, l, "usr_alex", 0) // the author is not woken
		waitDeliveries(t, l, "usr_carol", 0)

		it := items[0].(map[string]any)
		if it["msg_id"] != m["id"] || it["state"] != "pending" || it["seq"] == nil {
			t.Fatalf("item %v", it)
		}
		for k := range it {
			if k != "delivery_id" && k != "msg_id" && k != "seq" && k != "state" {
				t.Fatalf("a delivery carries %q: %v", k, it)
			}
		}
		id := it["delivery_id"].(string)
		ackPath := delivPath() + "/" + id + "/ack"

		// Someone else's delivery, and one that doesn't exist: the same 404.
		carol, dee := as("usr_carol"), as("usr_dee")
		c1, o1 := l.call(t, "POST", ackPath, &carol, nil)
		c2, o2 := l.call(t, "POST", delivPath()+"/dlv_neverwas/ack", &carol, nil)
		c3, o3 := l.call(t, "POST", ackPath, &dee, nil)
		c4, _ := l.call(t, "POST", delivPath()+"/not%20an%20id/ack", &carol, nil)
		if c1 != http.StatusNotFound || c2 != c1 || c3 != c1 || c4 != c1 || fmt.Sprint(o1["error"]) != fmt.Sprint(o2["error"]) || fmt.Sprint(o3["error"]) != fmt.Sprint(o2["error"]) {
			t.Fatalf("acks of another's delivery: %d %v / %d %v / %d %v / %d", c1, o1, c2, o2, c3, o3, c4)
		}

		waitDeliveries(t, l, "usr_bob", 1) // the refused acks changed nothing
		bob := as("usr_bob")
		if code, out := l.call(t, "POST", ackPath+"?via=sms", &bob, nil); code != http.StatusBadRequest {
			t.Fatalf("via=sms: %d %v", code, out)
		}
		code, out := l.call(t, "POST", ackPath, &bob, nil)
		if code != http.StatusOK || out["changed"] != true || data(out)["delivery"].(map[string]any)["state"] != "acked" {
			t.Fatalf("ack: %d %v", code, out)
		}
		code, out = l.call(t, "POST", ackPath+"?via=push", &bob, nil)
		if code != http.StatusOK || out["changed"] != false {
			t.Fatalf("a second ack: %d %v", code, out)
		}
		waitDeliveries(t, l, "usr_bob", 0)
		waitDeliveries(t, l, "usr_dee", 1) // dee's own is untouched
		code, out = l.call(t, "GET", delivPath()+"?state=acked", &bob, nil)
		if code != http.StatusOK || len(data(out)["items"].([]any)) != 1 {
			t.Fatalf("acked list: %d %v", code, out)
		}
		for _, q := range []string{"?state=lost", "?after=x", "?after=-1", "?limit=0", fmt.Sprintf("?limit=%d", messaging.MaxHistory+1), "?limit=x"} {
			if code, out := l.call(t, "GET", delivPath()+q, &bob, nil); code != http.StatusBadRequest {
				t.Errorf("%s: %d %v", q, code, out)
			}
		}
		seq := uint64(it["seq"].(float64))
		code, out = l.call(t, "GET", delivPath()+fmt.Sprintf("?state=acked&after=%d&limit=5", seq), &bob, nil)
		if code != http.StatusOK || len(data(out)["items"].([]any)) != 0 || uint64(data(out)["next"].(float64)) != seq {
			t.Fatalf("after the acked one: %d %v", code, out)
		}
	})
}

// The deliveries routes need an assertion like every link route, and a
// store failure under them is "unavailable", never a partial answer.
func TestLinkDeliveriesRefusalsAndFailures(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		for _, p := range []struct{ method, path string }{{"GET", delivPath()}, {"POST", delivPath() + "/dlv_x/ack"}} {
			if code, out := l.call(t, p.method, p.path, nil, nil); code != http.StatusUnauthorized {
				t.Errorf("%s %s with no assertion: %d %v", p.method, p.path, code, out)
			}
		}
		c := member()
		if _, err := l.h.st.DB().Exec(`DROP TABLE deliveries`); err != nil {
			t.Fatal(err)
		}
		for _, p := range []struct{ method, path string }{{"GET", delivPath()}, {"POST", delivPath() + "/dlv_x/ack"}} {
			code, out := l.call(t, p.method, p.path, &c, nil)
			if e, _ := out["error"].(map[string]any); code != http.StatusServiceUnavailable || e["code"] != "unavailable" {
				t.Errorf("%s %s, store failing: %d %v", p.method, p.path, code, out)
			}
		}
	})
}

// list?id= with the stream down is "unavailable", not "not found".
func TestLinkGetOneStreamDown(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		m := sendTo(t, l, "usr_alex", map[string]any{"body": "x"})
		l.h.srv.bus.Close()
		c := member()
		code, out := l.call(t, "GET", msgsPath("acme", "general")+"?id="+m["id"].(string), &c, nil)
		if e, _ := out["error"].(map[string]any); code != http.StatusServiceUnavailable || e["code"] != "unavailable" {
			t.Fatalf("%d %v", code, out)
		}
	})
}

// GET …/deliveries reads its fields from a JSON body (as core's CLI sends a
// GET's fields) or from the query, the same as messages list: each field
// works in both forms, and a bad body is refused, never read as defaults.
func TestLinkDeliveriesBodyOrQuery(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		to := []map[string]string{{"kind": "user", "id": "usr_bob"}}
		sendTo(t, l, "usr_alex", map[string]any{"body": "one", "to": to})
		sendTo(t, l, "usr_alex", map[string]any{"body": "two", "to": to})
		sendTo(t, l, "usr_alex", map[string]any{"body": "three", "to": to})
		pending := waitDeliveries(t, l, "usr_bob", 3)
		first := pending[0].(map[string]any)
		seq1 := uint64(first["seq"].(float64))
		bob := as("usr_bob")
		if code, out := l.call(t, "POST", delivPath()+"/"+first["delivery_id"].(string)+"/ack", &bob, nil); code != http.StatusOK {
			t.Fatalf("ack: %d %v", code, out)
		}

		count := func(t *testing.T, code int, out map[string]any) int {
			t.Helper()
			if code != http.StatusOK {
				t.Fatalf("%d %v", code, out)
			}
			return len(data(out)["items"].([]any))
		}
		for _, row := range []struct {
			name  string
			query string
			body  map[string]any
			want  int
		}{
			{"state acked", "?state=acked", map[string]any{"state": "acked"}, 1},
			{"state pending", "?state=pending", map[string]any{"state": "pending"}, 2},
			{"after the first", fmt.Sprintf("?after=%d", seq1), map[string]any{"after": seq1}, 2},
			{"limit 1", "?limit=1", map[string]any{"limit": 1}, 1},
			{"all three", fmt.Sprintf("?state=pending&after=%d&limit=1", seq1), map[string]any{"state": "pending", "after": seq1, "limit": 1}, 1},
		} {
			code, out := l.call(t, "GET", delivPath()+row.query, &bob, nil)
			if got := count(t, code, out); got != row.want {
				t.Errorf("%s by query: %d items, want %d", row.name, got, row.want)
			}
			code, out = l.call(t, "GET", delivPath(), &bob, row.body)
			if got := count(t, code, out); got != row.want {
				t.Errorf("%s by body: %d items, want %d", row.name, got, row.want)
			}
		}
		for name, body := range map[string]any{
			"an unknown field": map[string]any{"status": "acked"},
			"a bad state":      map[string]any{"state": "lost"},
			"after too big":    map[string]any{"after": uint64(math.MaxInt64) + 1},
			"after negative":   map[string]any{"after": -1},
			"after a string":   map[string]any{"after": "5"},
			"limit 0":          map[string]any{"limit": 0},
			"limit too big":    map[string]any{"limit": messaging.MaxHistory + 1},
			"not an object":    []int{1},
		} {
			if code, out := l.call(t, "GET", delivPath(), &bob, body); code != http.StatusBadRequest {
				t.Errorf("%s: %d %v", name, code, out)
			}
		}
		// Two objects in one body.
		req := httptest.NewRequest("GET", delivPath(), strings.NewReader(`{"state":"acked"}{"state":"failed"}`))
		req.Header.Set(hdrAssertion, l.sig.Assert("dispatch", bob, "req_twice", time.Now()))
		rec := httptest.NewRecorder()
		l.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("two objects: %d %s", rec.Code, rec.Body)
		}
		if code, out := l.call(t, "GET", delivPath()+fmt.Sprintf("?after=%d", uint64(math.MaxInt64)+1), &bob, nil); code != http.StatusBadRequest {
			t.Errorf("query after too big: %d %v", code, out)
		}
	})
}
