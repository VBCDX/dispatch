package server

// The general-use group: a consumer that is not this repository walks every
// extension point docs/agent-protocol.md documents, end to end, using only the
// documented headers, frames and routes. Its data is testdata/general-use/
// consumer.json, and nothing here imports a Dispatch client: this is what a
// third party reads the document and writes.
//
// The tests are named so the group runs alone:
//
//	go test -run '^TestGeneralUse' ./internal/server
//
// The fixture's names are also asserted absent from ci/general-use/first-party.txt,
// so the fixture cannot quietly become a first-party name that the server may
// special-case.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/VBCDX/dispatch/internal/store"
	"github.com/VBCDX/dispatch/internal/store/storetest"
)

type generalUseFixture struct {
	Consumer  string            `json:"consumer"`
	Workspace string            `json:"workspace"`
	Agent     string            `json:"agent"`
	Root      generalUseMessage `json:"root"`
	Reply     generalUseMessage `json:"reply"`
	HTTP      generalUseMessage `json:"http"`
}

type generalUseMessage struct {
	Body    string          `json:"body"`
	Payload json.RawMessage `json:"payload"`
}

// The protocol's own field names, read from docs/agent-protocol.md rather than
// from an internal type: a frame this parser cannot read is a protocol break.
type generalUseIDName struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type generalUseAuthor struct {
	Kind  string `json:"kind"`
	ID    string `json:"id"`
	Label string `json:"label"`
}

type generalUseMessageJSON struct {
	ID          string           `json:"id"`
	OrgID       string           `json:"org_id"`
	WorkspaceID string           `json:"workspace_id"`
	Author      generalUseAuthor `json:"author"`
	Body        string           `json:"body"`
	ThreadID    string           `json:"thread_id"`
	Payload     json.RawMessage  `json:"payload"`
}

type generalUseFrame struct {
	Op         string                 `json:"op"`
	ID         string                 `json:"id"`
	Seq        uint64                 `json:"seq"`
	Message    *generalUseMessageJSON `json:"message"`
	Error      string                 `json:"error"`
	Rule       string                 `json:"rule"`
	Detail     string                 `json:"detail"`
	Agent      generalUseIDName       `json:"agent"`
	Workspace  generalUseIDName       `json:"workspace"`
	Read       bool                   `json:"read"`
	Write      bool                   `json:"write"`
	ResumeFrom uint64                 `json:"resume_from"`
}

// generalUseAgent is the third-party consumer: both tokens on every request,
// as the Credentials section documents.
type generalUseAgent struct {
	t              *testing.T
	base           string
	agentToken     string
	workspaceToken string
	agentID        string
	workspaceID    string
	client         *http.Client
}

func loadGeneralUseFixture(t *testing.T) generalUseFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "general-use", "consumer.json"))
	if err != nil {
		t.Fatalf("the general-use fixture: %v", err)
	}
	var fx generalUseFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatalf("the general-use fixture: %v", err)
	}
	for name, value := range map[string]string{
		"consumer": fx.Consumer, "workspace": fx.Workspace, "agent": fx.Agent,
		"root.body": fx.Root.Body, "reply.body": fx.Reply.Body, "http.body": fx.HTTP.Body,
	} {
		if strings.TrimSpace(value) == "" {
			t.Fatalf("the general-use fixture has no %s", name)
		}
	}
	for name, payload := range map[string]json.RawMessage{"root": fx.Root.Payload, "reply": fx.Reply.Payload, "http": fx.HTTP.Payload} {
		if len(payload) == 0 {
			t.Fatalf("the general-use fixture has no %s.payload", name)
		}
	}
	return fx
}

// assertFixtureIsThirdParty holds the fixture to what it claims: its names are
// not first-party entries, so the server has no reason to special-case them.
func assertFixtureIsThirdParty(t *testing.T, fx generalUseFixture) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "ci", "general-use", "first-party.txt"))
	if err != nil {
		t.Fatalf("read the first-party list: %v", err)
	}
	declared := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if name, _, ok := strings.Cut(line, "\t"); ok {
			declared[strings.TrimSpace(name)] = true
		}
	}
	for _, name := range []string{fx.Consumer, fx.Workspace, fx.Agent} {
		if declared[name] {
			t.Fatalf("the fixture name %q is a first-party entry: the fixture must be a third party, or nothing here proves a third party's path", name)
		}
	}
}

// headers is what every request sends: the two required tokens, and any
// documented optional header the caller adds.
func (g *generalUseAgent) headers(extra map[string]string) http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+g.agentToken)
	h.Set(hdrWorkspaceToken, g.workspaceToken)
	for name, value := range extra {
		h.Set(name, value)
	}
	return h
}

func (g *generalUseAgent) callHeaders(method, path string, body any, h http.Header) (int, []byte) {
	g.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			g.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
		if h.Get("Content-Type") == "" {
			h.Set("Content-Type", "application/json")
		}
	}
	req, err := http.NewRequestWithContext(g.t.Context(), method, g.base+path, rd)
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header = h
	res, err := g.client.Do(req)
	if err != nil {
		g.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		g.t.Fatalf("%s %s: read the answer: %v", method, path, err)
	}
	return res.StatusCode, out
}

func (g *generalUseAgent) call(method, path string, body any, extra map[string]string) (int, []byte) {
	g.t.Helper()
	return g.callHeaders(method, path, body, g.headers(extra))
}

func (g *generalUseAgent) dial(extra map[string]string) *websocket.Conn {
	g.t.Helper()
	url := "ws" + strings.TrimPrefix(g.base, "http") + "/agent/v1/ws"
	ctx, cancel := context.WithTimeout(g.t.Context(), wsEventWait)
	defer cancel()
	conn, res, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: g.headers(extra)})
	if err != nil {
		status := 0
		if res != nil {
			status = res.StatusCode
		}
		g.t.Fatalf("dial the agent socket: %v (status %d)", err, status)
	}
	conn.SetReadLimit(1 << 20)
	// No cleanup here: a subtest's t would close the socket when that subtest
	// ends, and the group's socket outlives its first subtest. The group closes it.
	return conn
}

func (g *generalUseAgent) frame(conn *websocket.Conn) generalUseFrame {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(g.t.Context(), wsEventWait)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		g.t.Fatalf("read a frame: %v", err)
	}
	var f generalUseFrame
	if err := json.Unmarshal(data, &f); err != nil {
		g.t.Fatalf("a frame is not JSON: %v", err)
	}
	return f
}

// collect reads until every wanted op has arrived, skipping frames of another op
// (the protocol says a send's "sent" and the agent's own "msg" copy may arrive in
// either order). An error frame is never skipped.
func (g *generalUseAgent) collect(conn *websocket.Conn, ops ...string) map[string]generalUseFrame {
	g.t.Helper()
	wanted := map[string]bool{}
	for _, op := range ops {
		wanted[op] = true
	}
	out := map[string]generalUseFrame{}
	for len(out) < len(ops) {
		f := g.frame(conn)
		if f.Op == "error" && !wanted["error"] {
			g.t.Fatalf("unexpected error frame: %+v", f)
		}
		if wanted[f.Op] {
			out[f.Op] = f
		}
	}
	return out
}

func (g *generalUseAgent) writeFrame(conn *websocket.Conn, frame any) {
	g.t.Helper()
	raw, err := json.Marshal(frame)
	if err != nil {
		g.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(g.t.Context(), wsEventWait)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		g.t.Fatalf("write a frame: %v", err)
	}
}

func sameJSON(t *testing.T, got, want json.RawMessage) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("payload is not JSON: %v (%s)", err, got)
	}
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatalf("fixture payload is not JSON: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("payload = %s, want %s", got, want)
	}
}

func mustJSON(t *testing.T, raw []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("answer is not JSON: %v (%s)", err, raw)
	}
}

func TestGeneralUseAgentProtocol(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		fx := loadGeneralUseFixture(t)
		assertFixtureIsThirdParty(t, fx)

		h := seededHarness(t, b)
		dana := h.person("u_dana")

		// "The same actions are in the API": the third party makes its workspace
		// and connects its agent the way an admin would.
		ws := decode[struct {
			Workspace struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"workspace"`
		}](t, h.post(dana, "/api/v1/orgs/org_acme/workspaces", map[string]string{"name": fx.Workspace}, http.StatusCreated)).Workspace
		c := decode[connectJSON](t, h.post(dana, "/api/v1/orgs/org_acme/workspaces/"+ws.ID+"/agents",
			map[string]string{"label": fx.Agent}, http.StatusCreated))
		if ws.ID == "" || c.Agent.ID == "" || c.Agent.Name != fx.Agent || c.Workspace.ID != ws.ID {
			t.Fatalf("the third party's workspace and agent: %+v, %+v", ws, c)
		}

		agent := &generalUseAgent{
			t: t, base: h.ts.URL, agentToken: c.AgentToken, workspaceToken: c.WorkspaceToken,
			agentID: c.Agent.ID, workspaceID: ws.ID, client: &http.Client{Timeout: wsEventWait},
		}
		var (
			conn     *websocket.Conn
			rootID   string
			reply    *generalUseMessageJSON
			replySeq uint64
		)
		t.Cleanup(func() {
			if conn != nil {
				_ = conn.CloseNow()
			}
		})

		t.Run("me", func(t *testing.T) {
			agent.t = t // failures belong to this subtest, not the group
			code, body := agent.call(http.MethodGet, "/agent/v1/me", nil, nil)
			if code != http.StatusOK {
				t.Fatalf("GET /agent/v1/me = %d: %s", code, body)
			}
			var me struct {
				Agent     generalUseIDName `json:"agent"`
				Workspace generalUseIDName `json:"workspace"`
				Read      bool             `json:"read"`
				Write     bool             `json:"write"`
			}
			mustJSON(t, body, &me)
			if me.Agent.ID != c.Agent.ID || me.Agent.Name != fx.Agent || me.Workspace.ID != ws.ID ||
				me.Workspace.Name != fx.Workspace || !me.Read || !me.Write {
				t.Fatalf("me = %+v, want the fixture's agent and workspace with read and write", me)
			}

			// The optional id headers are accepted when they agree with the tokens.
			code, body = agent.call(http.MethodGet, "/agent/v1/me", nil, map[string]string{
				hdrAgentID: c.Agent.ID, hdrWorkspaceID: ws.ID,
			})
			if code != http.StatusOK {
				t.Fatalf("me with matching id headers = %d: %s", code, body)
			}
			// One that disagrees with the token is 401, as is a request without the
			// workspace token at all.
			code, body = agent.call(http.MethodGet, "/agent/v1/me", nil, map[string]string{hdrAgentID: "ag_not_this_agent"})
			if code != http.StatusUnauthorized || !strings.Contains(string(body), `"error":"unauthenticated"`) {
				t.Fatalf("me with a mismatched agent id = %d: %s, want 401 unauthenticated", code, body)
			}
			code, body = agent.callHeaders(http.MethodGet, "/agent/v1/me", nil, http.Header{
				"Authorization": {"Bearer " + c.AgentToken},
			})
			if code != http.StatusUnauthorized || !strings.Contains(string(body), `"error":"unauthenticated"`) {
				t.Fatalf("me without the workspace token = %d: %s, want 401 unauthenticated", code, body)
			}
		})

		t.Run("socket", func(t *testing.T) {
			agent.t = t // failures belong to this subtest, not the group
			conn = agent.dial(nil)
			ready := agent.collect(conn, "ready")["ready"]
			if ready.Agent.ID != c.Agent.ID || ready.Agent.Name != fx.Agent || ready.Workspace.ID != ws.ID ||
				ready.Workspace.Name != fx.Workspace || !ready.Read || !ready.Write {
				t.Fatalf("ready = %+v, want the fixture's agent and workspace with read and write", ready)
			}

			// send: a body and a payload, answered by "sent" and the agent's own copy.
			agent.writeFrame(conn, map[string]any{"op": "send", "id": "c-root", "body": fx.Root.Body, "payload": fx.Root.Payload})
			got := agent.collect(conn, "sent", "msg")
			sent := got["sent"]
			if sent.ID != "c-root" || sent.Seq == 0 || sent.Message == nil {
				t.Fatalf("sent = %+v", sent)
			}
			rootID = sent.Message.ID
			if sent.Message.Body != fx.Root.Body || sent.Message.WorkspaceID != ws.ID ||
				sent.Message.Author.Kind != "agent" || sent.Message.Author.ID != c.Agent.ID || sent.Message.Author.Label != fx.Agent {
				t.Fatalf("sent message = %+v", sent.Message)
			}
			sameJSON(t, sent.Message.Payload, fx.Root.Payload)
			if got["msg"].Message == nil || got["msg"].Message.ID != rootID || got["msg"].Seq != sent.Seq {
				t.Fatalf("the agent's own copy = %+v", got["msg"])
			}

			// A reply names the thread's first message; the reply's seq advances.
			agent.writeFrame(conn, map[string]any{"op": "send", "id": "c-reply", "body": fx.Reply.Body, "thread_id": rootID, "payload": fx.Reply.Payload})
			replyFrame := agent.collect(conn, "sent")["sent"]
			reply, replySeq = replyFrame.Message, replyFrame.Seq
			if reply == nil || reply.ThreadID != rootID || reply.Body != fx.Reply.Body || replySeq == 0 {
				t.Fatalf("reply = %+v", reply)
			}
			sameJSON(t, reply.Payload, fx.Reply.Payload)

			// ping is answered by pong with the same id.
			agent.writeFrame(conn, map[string]any{"op": "ping", "id": "p1"})
			if pong := agent.collect(conn, "pong")["pong"]; pong.ID != "p1" {
				t.Fatalf("pong = %+v, want id p1", pong)
			}

			// A reply to a reply is refused as invalid, and an unknown thread as
			// not_found; neither is stored, and the socket stays open.
			agent.writeFrame(conn, map[string]any{"op": "send", "id": "c-nested", "body": "nested", "thread_id": reply.ID})
			if e := agent.collect(conn, "error")["error"]; e.ID != "c-nested" || e.Error != "invalid" {
				t.Fatalf("reply to a reply = %+v, want invalid", e)
			}
			agent.writeFrame(conn, map[string]any{"op": "send", "id": "c-unknown", "body": "unknown", "thread_id": "msg_not_in_this_workspace"})
			if e := agent.collect(conn, "error")["error"]; e.ID != "c-unknown" || e.Error != "not_found" {
				t.Fatalf("unknown thread = %+v, want not_found", e)
			}
		})

		t.Run("resume", func(t *testing.T) {
			agent.t = t // failures belong to this subtest, not the group
			agent.writeFrame(conn, map[string]any{"op": "ack", "seq": replySeq})
			_ = conn.CloseNow()
			// Offline implies the ack is stored: the read loop handles the ack
			// before it sees the close, and the membership goes offline last.
			h.waitAgent(t, dana, ws.ID, c.Agent.ID, func(a agentMemberJSON) bool { return !a.Online })

			// Sent while the consumer is away: it is waiting on the reconnect.
			code, body := agent.call(http.MethodPost, "/agent/v1/messages", map[string]any{"body": fx.HTTP.Body, "payload": fx.HTTP.Payload}, nil)
			if code != http.StatusCreated {
				t.Fatalf("POST /agent/v1/messages while away = %d: %s", code, body)
			}
			var send struct {
				Seq     uint64                 `json:"seq"`
				Message *generalUseMessageJSON `json:"message"`
			}
			mustJSON(t, body, &send)
			if send.Message == nil || send.Seq <= replySeq {
				t.Fatalf("the send while away = %+v", send)
			}

			conn = agent.dial(nil)
			ready := agent.collect(conn, "ready")["ready"]
			if ready.ResumeFrom != replySeq+1 {
				t.Fatalf("resume_from = %d, want %d (the acknowledged seq + 1)", ready.ResumeFrom, replySeq+1)
			}
			next := agent.collect(conn, "msg")["msg"]
			if next.Message == nil || next.Message.ID != send.Message.ID || next.Seq != send.Seq {
				t.Fatalf("first delivery after the reconnect = %+v, want the message sent while away and no acknowledged one", next)
			}
		})

		t.Run("http", func(t *testing.T) {
			agent.t = t // failures belong to this subtest, not the group
			code, body := agent.call(http.MethodPost, "/agent/v1/messages", map[string]any{"body": fx.HTTP.Body, "payload": fx.HTTP.Payload}, nil)
			if code != http.StatusCreated {
				t.Fatalf("the documented send = %d: %s", code, body)
			}
			var send struct {
				Seq     uint64                 `json:"seq"`
				Message *generalUseMessageJSON `json:"message"`
			}
			mustJSON(t, body, &send)
			if send.Seq == 0 || send.Message == nil || send.Message.Body != fx.HTTP.Body ||
				send.Message.WorkspaceID != ws.ID || send.Message.Author.Kind != "agent" || send.Message.Author.ID != c.Agent.ID {
				t.Fatalf("the documented send = %+v", send)
			}
			sameJSON(t, send.Message.Payload, fx.HTTP.Payload)

			// A reply to a reply is 400; a thread in no workspace here is 404; an
			// empty body is 400.
			code, body = agent.call(http.MethodPost, "/agent/v1/messages", map[string]any{"body": "nested", "thread_id": reply.ID}, nil)
			if code != http.StatusBadRequest || !strings.Contains(string(body), `"error":"invalid"`) {
				t.Fatalf("a reply to a reply = %d: %s, want 400 invalid", code, body)
			}
			code, body = agent.call(http.MethodPost, "/agent/v1/messages", map[string]any{"body": "unknown", "thread_id": "msg_not_in_this_workspace"}, nil)
			if code != http.StatusNotFound || !strings.Contains(string(body), `"error":"not_found"`) {
				t.Fatalf("an unknown thread = %d: %s, want 404 not_found", code, body)
			}
			code, body = agent.call(http.MethodPost, "/agent/v1/messages", map[string]string{"body": "   "}, nil)
			if code != http.StatusBadRequest || !strings.Contains(string(body), `"error":"invalid"`) {
				t.Fatalf("a blank body = %d: %s, want 400 invalid", code, body)
			}
		})

		t.Run("membership", func(t *testing.T) {
			agent.t = t // failures belong to this subtest, not the group
			members := decode[struct {
				Members []struct {
					ID       string `json:"id"`
					MemberID string `json:"member_id"`
				} `json:"members"`
			}](t, h.get(dana.c, "/api/v1/orgs/org_acme/workspaces/"+ws.ID+"/members", http.StatusOK))
			membership := ""
			for _, m := range members.Members {
				if m.MemberID == c.Agent.ID {
					membership = m.ID
				}
			}
			if membership == "" {
				t.Fatalf("the agent has no membership: %+v", members.Members)
			}
			setWrite := func(write bool) {
				t.Helper()
				res := h.do(dana.c, http.MethodPatch, "/api/v1/orgs/org_acme/workspaces/"+ws.ID+"/members/"+membership,
					map[string]bool{"write": write}, http.Header{csrfHeader: {dana.csrf}})
				if res.StatusCode != http.StatusOK {
					t.Fatalf("set write=%v = %d: %s", write, res.StatusCode, readAll(t, res))
				}
			}

			setWrite(false)
			agent.writeFrame(conn, map[string]any{"op": "send", "id": "c-nowrite", "body": "no write", "payload": fx.Root.Payload})
			if e := agent.collect(conn, "error")["error"]; e.ID != "c-nowrite" || e.Error != "forbidden" || e.Rule != store.RuleMembership {
				t.Fatalf("a socket send without write = %+v, want forbidden naming the membership rule", e)
			}
			code, body := agent.call(http.MethodPost, "/agent/v1/messages", map[string]any{"body": "no write"}, nil)
			if code != http.StatusForbidden || !strings.Contains(string(body), `"rule":"membership"`) {
				t.Fatalf("an HTTP send without write = %d: %s, want 403 naming the membership rule", code, body)
			}

			setWrite(true)
			agent.writeFrame(conn, map[string]any{"op": "send", "id": "c-write-again", "body": "write again", "payload": fx.Root.Payload})
			if sent := agent.collect(conn, "sent")["sent"]; sent.ID != "c-write-again" || sent.Seq == 0 {
				t.Fatalf("the same send with write back = %+v", sent)
			}
		})
	})
}
