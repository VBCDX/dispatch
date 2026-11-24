package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/messaging"
	"github.com/VBCDX/dispatch/internal/store/storetest"
)

// streamID is a live message frame's message id.
func streamID(t *testing.T, f wsOut) (id string, to []messaging.Recipient) {
	t.Helper()
	var m struct {
		ID string                `json:"id"`
		To []messaging.Recipient `json:"to"`
	}
	if err := json.Unmarshal(f.Data, &m); err != nil {
		t.Fatal(err)
	}
	return m.ID, m.To
}

// One targeted message (to Mia and agent alpha) next to a workspace-wide
// one, on every console and agent read path: the
// console list (2), the browser's live watch (3), an agent's live feed
// (4), a reply's root (5) and workspace ack events (7). Each recipient
// gets it; a workspace admin (Ravi) and another agent (beta) never do.
func TestTargetedMessagesOnConsoleAndAgentPaths(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		h.runArchiver()
		dana, mia, ravi := h.person("u_dana"), h.person("u_mia"), h.person("u_ravi")
		alphaT, betaT := h.enroll(dana, relWS, "alpha"), h.enroll(dana, relWS, "beta")
		alpha, beta := h.dialAgent(alphaT), h.dialAgent(betaT)

		miaW, raviW := h.mustDialWS(mia.c), h.mustDialWS(ravi.c)
		for _, w := range []*wsClient{miaW, raviW} {
			w.send(wsIn{Op: "watch", Org: "org_acme", Workspace: relWS})
			w.expect("watching")
		}

		msgs := "/api/v1/orgs/org_acme/workspaces/" + relWS + "/messages"
		res := h.post(dana, msgs, map[string]any{"body": "for Mia and alpha", "to": []map[string]string{
			{"kind": "user", "id": "u_mia"}, {"kind": "agent", "id": alphaT.Agent.ID}}}, http.StatusCreated)
		targeted := decode[struct {
			Message messaging.Message `json:"message"`
			Seq     uint64            `json:"seq"`
		}](t, res)
		res = h.post(dana, msgs, map[string]any{"body": "for everyone"}, http.StatusCreated)
		open := decode[struct {
			Message messaging.Message `json:"message"`
			Seq     uint64            `json:"seq"`
		}](t, res)

		// (4) agents: alpha gets both, in order; beta's first is the open one.
		if f := next(t, alpha, "msg"); f.Message.ID != targeted.Message.ID {
			t.Fatalf("alpha's first = %+v, want the targeted one", f)
		}
		if f := next(t, alpha, "msg"); f.Message.ID != open.Message.ID {
			t.Fatalf("alpha's second = %+v", f)
		}
		if f := next(t, beta, "msg"); f.Message.ID != open.Message.ID {
			t.Fatalf("beta got %+v, want only the open one", f)
		}
		// (3) the browser: Mia sees the targeted one first; Ravi only the open one.
		if id, to := streamID(t, miaW.expect("message")); id != targeted.Message.ID || len(to) != 2 {
			t.Fatalf("Mia's first live message = %s %v", id, to)
		}
		if id, _ := streamID(t, raviW.expect("message")); id != open.Message.ID {
			t.Fatalf("Ravi's first live message = %s, want the open one", id)
		}

		// (7) alpha acks the targeted one, then the open one: Ravi's socket
		// gets the second ack and never the first.
		ctx := context.Background()
		if err := alpha.Ack(ctx, targeted.Seq); err != nil {
			t.Fatal(err)
		}
		if err := alpha.Ack(ctx, open.Seq); err != nil {
			t.Fatal(err)
		}
		for {
			f := raviW.expect2("message", "event")
			if f.Op == "message" {
				t.Fatalf("Ravi got another message: %s", f.Data)
			}
			var e messaging.Event
			_ = json.Unmarshal(f.Data, &e)
			if e.Kind != "ack" || e.AgentID != alphaT.Agent.ID {
				continue
			}
			if e.Seq == targeted.Seq {
				t.Fatalf("Ravi was told alpha read the targeted message: %s", f.Data)
			}
			if e.Seq == open.Seq {
				break
			}
		}

		// (5) a reply: beta (outside) gets the same 404 as for a missing
		// root; alpha (a recipient) replies and its reply reaches Dana.
		var missing, hidden map[string]any
		r1 := h.agentPost(betaT, map[string]any{"body": "me too", "thread_id": targeted.Message.ID})
		r2 := h.agentPost(betaT, map[string]any{"body": "me too", "thread_id": "msg_neverwas"})
		_ = json.NewDecoder(r1.Body).Decode(&hidden)
		_ = json.NewDecoder(r2.Body).Decode(&missing)
		r1.Body.Close()
		r2.Body.Close()
		if r1.StatusCode != http.StatusNotFound || r2.StatusCode != r1.StatusCode || hidden["error"] != missing["error"] {
			t.Fatalf("beta's reply: %d %v; to a missing root: %d %v", r1.StatusCode, hidden, r2.StatusCode, missing)
		}
		r3 := h.agentPost(alphaT, map[string]any{"body": "on it", "thread_id": targeted.Message.ID})
		reply := decode[struct {
			Message messaging.Message `json:"message"`
		}](t, r3)
		if !reply.Message.VisibleTo("user", "u_dana") || !reply.Message.VisibleTo("user", "u_mia") || reply.Message.VisibleTo("user", "u_ravi") {
			t.Fatalf("the reply's audience = %v", reply.Message.To)
		}

		// (2) the console list, once archived: Mia and Dana see the targeted
		// one and the reply; Ravi, a workspace admin, sees neither.
		seen := func(p person) map[string]messageJSON {
			out := map[string]messageJSON{}
			for _, m := range decode[messagesResponse](t, h.get(p.c, msgs, http.StatusOK)).Messages {
				out[m.ID] = m
			}
			return out
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			m := seen(dana)
			if _, ok := m[reply.Message.ID]; ok {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the reply never reached the archive")
			}
			time.Sleep(50 * time.Millisecond)
		}
		for name, row := range map[string]struct {
			p    person
			want bool
		}{"dana": {dana, true}, "mia": {mia, true}, "ravi": {ravi, false}} {
			m := seen(row.p)
			_, t1 := m[targeted.Message.ID]
			_, t2 := m[reply.Message.ID]
			if _, ok := m[open.Message.ID]; !ok || t1 != row.want || t2 != row.want {
				t.Errorf("%s: open %v, targeted %v, reply %v; want targeted %v", name, ok, t1, t2, row.want)
			}
			if row.want && len(m[targeted.Message.ID].To) != 2 {
				t.Errorf("%s: the list's to = %v", name, m[targeted.Message.ID].To)
			}
		}
	})
}

// An agent can send a targeted message too, and the console's send refuses
// a bad to.
func TestTargetedSendFromAgentAndConsole(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		dana := h.person("u_dana")
		alphaT := h.enroll(dana, relWS, "alpha")
		res := h.agentPost(alphaT, map[string]any{"body": "to Dana", "to": []map[string]string{{"kind": "user", "id": "u_dana"}}})
		if res.StatusCode != http.StatusCreated {
			t.Fatalf("agent send: %d %s", res.StatusCode, readAll(t, res))
		}
		if body := readAll(t, res); !strings.Contains(body, `"to":[{"kind":"user","id":"u_dana"}]`) {
			t.Fatalf("agent send reply = %s", body)
		}
		res = h.agentPost(alphaT, map[string]any{"body": "x", "to": []any{}})
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("agent send with to []: %d", res.StatusCode)
		}
		h.post(dana, "/api/v1/orgs/org_acme/workspaces/"+relWS+"/messages",
			map[string]any{"body": "x", "to": []map[string]string{{"kind": "team", "id": "t1"}}}, http.StatusBadRequest)
	})
}

// A watched frame that can't be read is never forwarded (fail closed).
func TestWatchVisible(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		data string
		want bool
	}{
		{`{"id":"m","author":{"kind":"user","id":"u_a"}}`, true},
		{`{"id":"m","author":{"kind":"user","id":"u_a"},"to":[{"kind":"user","id":"u_b"}]}`, false},
		{`{"id":"m","author":{"kind":"user","id":"u_me"},"to":[{"kind":"user","id":"u_b"}]}`, true},
		{`{"id":"m","author":{"kind":"user","id":"u_a"},"to":[{"kind":"user","id":"u_me"}]}`, true},
		{`{"id":"m","author":{"kind":"user","id":"u_a"},"to":[{"kind":"agent","id":"u_me"}]}`, false},
		{`not json`, false},
	} {
		if got := watchVisible([]byte(row.data), "u_me"); got != row.want {
			t.Errorf("watchVisible(%s) = %v, want %v", row.data, got, row.want)
		}
	}
}
