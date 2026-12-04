package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/messaging"
	"github.com/VBCDX/dispatch/internal/store"
	"github.com/VBCDX/dispatch/internal/store/storetest"
)

// A reply is stored only when its thread_id names the first message of a
// thread in the sender's own org and workspace. Every send
// path runs over the same rows: the web app, an agent over HTTP and over
// its socket and the control-plane link. A refused send stores nothing.
// relBase is the seeded workspace relWS, in the console API.
const relBase = "/api/v1/orgs/org_acme/workspaces/" + relWS

func TestReplyNeedsARootInTheSameWorkspace(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b) // a seeded harness with the archiver and the link
		h := l.h
		ctx := context.Background()
		dana := h.person("u_dana")
		agentT := h.enroll(dana, relWS, "replier")
		sock := h.dialAgent(agentT)
		claims := member()
		// The archive needs real rows for the orgs and workspaces it files
		// messages under: the link's two, and the seed's ws_inc (org_acme).
		for _, ws := range []string{cpWS, "ws_cpother106"} {
			if err := h.st.EnsureLinkedWorkspace(ctx, cpOrg, ws, time.Now()); err != nil {
				t.Fatal(err)
			}
		}

		// What a send answers: its HTTP status (a socket's sent frame is 201,
		// its error frame the status of that error code).
		type path struct {
			name    string
			org, ws string
			// Real workspaces of the same org and of another org, for the
			// archive rows.
			sibling, foreignOrg, foreignWS string
			send                           func(body, thread string) int
		}
		frameStatus := map[string]int{"not_found": http.StatusNotFound, "invalid": http.StatusBadRequest}
		var sockN int
		paths := []path{
			{"web app", "org_acme", relWS, "ws_inc", cpOrg, cpWS, func(body, thread string) int {
				return h.do(dana.c, http.MethodPost, relBase+"/messages", map[string]string{"body": body, "thread_id": thread},
					http.Header{csrfHeader: {dana.csrf}}).StatusCode
			}},
			{"agent HTTP", "org_acme", relWS, "ws_inc", cpOrg, cpWS, func(body, thread string) int {
				return h.agentPost(agentT, map[string]string{"body": body, "thread_id": thread}).StatusCode
			}},
			{"agent socket", "org_acme", relWS, "ws_inc", cpOrg, cpWS, func(body, thread string) int {
				sockN++
				id := fmt.Sprint("s", sockN)
				if err := sock.Send(ctx, id, body, thread); err != nil {
					t.Fatal(err)
				}
				rctx, cancel := context.WithTimeout(ctx, wsEventWait)
				defer cancel()
				for {
					f, err := sock.Next(rctx)
					if err != nil {
						t.Fatalf("socket send %s: %v", body, err)
					}
					switch {
					case f.ID != id: // its own copy of a message, or another frame
					case f.Op == "sent":
						return http.StatusCreated
					case f.Op == "error" && frameStatus[f.Error] != 0:
						return frameStatus[f.Error]
					default:
						t.Fatalf("socket send %s: frame %+v", body, f)
					}
				}
			}},
			{"control-plane link", cpOrg, cpWS, "ws_cpother106", "org_acme", relWS, func(body, thread string) int {
				code, out := l.call(t, http.MethodPost, msgsPath(cpOrg, cpWS), &claims, map[string]string{"body": body, "thread_id": thread})
				if code == http.StatusNotFound {
					if e, _ := out["error"].(map[string]any); e["exit"] != float64(8) {
						t.Errorf("link not found: %v, want exit 8", out)
					}
				}
				return code
			}},
		}

		publish := func(org, ws, thread string) string {
			t.Helper()
			m, err := messaging.NewMessage(org, ws, messaging.Author{Kind: "user", ID: "u_dana", Label: "Dana"}, "root", nil, thread, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := h.srv.hub.Publish(ctx, m); err != nil {
				t.Fatal(err)
			}
			return m.ID
		}
		// Only in the archive: a message older than the stream, or from
		// before per-message subjects.
		archived := func(org, ws, thread string) string {
			t.Helper()
			id := store.NewID("msg")
			if _, err := h.st.ArchiveMessage(ctx, store.ArchivedMessage{
				ID: id, OrgID: org, WorkspaceID: ws, AuthorKind: "user", AuthorID: "u_dana", Body: "old",
				ThreadRootID: thread, CreatedAt: time.Now().Add(-30 * 24 * time.Hour), Trk: store.NewID("trk"),
			}); err != nil {
				t.Fatal(err)
			}
			return id
		}

		for _, p := range paths {
			root := publish(p.org, p.ws, "")
			oldRoot := archived(p.org, p.ws, "")
			rows := []struct {
				name   string
				thread string
				want   int
			}{
				{"no thread", "", http.StatusCreated},
				{"a root in the stream", root, http.StatusCreated},
				{"a root only in the archive", oldRoot, http.StatusCreated},
				{"an unknown id", "msg_doesnotexist000", http.StatusNotFound},
				{"another workspace of the org", publish(p.org, "ws_other106", ""), http.StatusNotFound},
				{"another org, same workspace id", publish("org_other106", p.ws, ""), http.StatusNotFound},
				{"another org's workspace", publish("org_other106", "ws_other106", ""), http.StatusNotFound},
				{"archived, another workspace", archived(p.org, p.sibling, ""), http.StatusNotFound},
				{"archived, another org", archived(p.foreignOrg, p.foreignWS, ""), http.StatusNotFound},
				// A reply goes to the thread's first message, never to another reply.
				{"a reply in the stream", publish(p.org, p.ws, root), http.StatusBadRequest},
				{"a reply only in the archive", archived(p.org, p.ws, oldRoot), http.StatusBadRequest},
			}
			for _, r := range rows {
				body := "accepted " + p.name + ": " + r.name
				if r.want != http.StatusCreated {
					body = "refused " + p.name + ": " + r.name
				}
				if got := p.send(body, r.thread); got != r.want {
					t.Errorf("%s, thread_id %s: status %d, want %d", p.name, r.name, got, r.want)
				}
			}
		}

		// Nothing refused reached the stream, so nothing reaches the archive.
		for _, sc := range [][2]string{{"org_acme", relWS}, {cpOrg, cpWS}} {
			var stored []string
			for after := uint64(0); ; {
				page, err := h.srv.hub.History(ctx, sc[1], after, messaging.MaxHistory)
				if err != nil {
					t.Fatal(err)
				}
				if len(page) == 0 {
					break
				}
				for _, m := range page {
					stored = append(stored, m.Message.Body)
				}
				after = page[len(page)-1].Seq
			}
			accepted := 0
			for _, body := range stored {
				if strings.HasPrefix(body, "refused ") {
					t.Errorf("%s: a refused send was stored: %q", sc[1], body)
				}
				if strings.HasPrefix(body, "accepted ") {
					accepted++
				}
			}
			// Three accepted sends per path: relWS has three (web app, agent HTTP,
			// agent socket), cpWS one (the link).
			if want := map[string]int{relWS: 9, cpWS: 3}[sc[1]]; accepted != want {
				t.Errorf("%s: %d accepted sends stored, want %d", sc[1], accepted, want)
			}
		}
	})
}

// A message published before per-message subjects (on ws.<ws>.msg) is still
// read: the history, the archive and the thread check's archive lookup see
// it, so an upgrade loses nothing.
func TestMessagesFromBeforePerMessageSubjectsStillRead(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		h.runArchiver()
		ctx := context.Background()
		m, err := messaging.NewMessage("org_acme", relWS, messaging.Author{Kind: "user", ID: "u_dana", Label: "Dana"}, "legacy root", nil, "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(m)
		if _, err := h.srv.bus.JetStream().Publish(ctx, "ws."+relWS+".msg", data); err != nil {
			t.Fatal(err)
		}
		page, err := h.srv.hub.History(ctx, relWS, 0, messaging.MaxHistory)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, s := range page {
			found = found || s.Message.ID == m.ID
		}
		if !found {
			t.Fatal("history misses a message on the legacy subject")
		}
		deadline := time.Now().Add(wsEventWait)
		for {
			if _, ok, err := h.st.MessageThreadRoot(ctx, "org_acme", relWS, m.ID); err != nil {
				t.Fatal(err)
			} else if ok {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the archiver never stored a message on the legacy subject")
			}
			time.Sleep(20 * time.Millisecond)
		}
		dana := h.person("u_dana")
		h.post(dana, relBase+"/messages", map[string]string{"body": "reply to legacy", "thread_id": m.ID}, http.StatusCreated)
	})
}

// A reply's thread check reads the stream first and the archive only when
// the stream missed the root, so a reply to a root published a moment ago
// never waits for a query against the archive (the hot-path for the
// stream-first change). This counts the archive lookup: zero for a root the
// stream holds, one for a root only the archive has. A check that reads the
// archive on every reply, even when the stream answered, fails here.
func TestReplyToAStreamRootDoesNotReadTheArchive(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		l := newLinkT(t, b)
		h := l.h
		ctx := context.Background()
		dana := h.person("u_dana")
		// The archive needs real rows for the orgs and workspaces it files
		// messages under: the link's two.
		for _, ws := range []string{cpWS, "ws_cpother106"} {
			if err := h.st.EnsureLinkedWorkspace(ctx, cpOrg, ws, time.Now()); err != nil {
				t.Fatal(err)
			}
		}

		var archiveReads atomic.Int32
		storeLookup := h.srv.threadRoot
		h.srv.threadRoot = func(ctx context.Context, orgID, workspaceID, id string) (store.ThreadRoot, bool, error) {
			archiveReads.Add(1)
			return storeLookup(ctx, orgID, workspaceID, id)
		}
		send := func(body, thread string) int {
			return h.do(dana.c, http.MethodPost, relBase+"/messages",
				map[string]string{"body": body, "thread_id": thread},
				http.Header{csrfHeader: {dana.csrf}}).StatusCode
		}

		root, err := messaging.NewMessage("org_acme", relWS, messaging.Author{Kind: "user", ID: "u_dana", Label: "Dana"}, "root", nil, "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.srv.hub.Publish(ctx, root); err != nil {
			t.Fatal(err)
		}
		archiveReads.Store(0)
		if got := send("reply to a root in the stream", root.ID); got != http.StatusCreated {
			t.Errorf("reply to a root in the stream = %d, want %d", got, http.StatusCreated)
		}
		if n := archiveReads.Load(); n != 0 {
			t.Errorf("a reply to a root the stream held read the archive %d times, want 0", n)
		}

		old := store.NewID("msg")
		if _, err := h.st.ArchiveMessage(ctx, store.ArchivedMessage{
			ID: old, OrgID: "org_acme", WorkspaceID: relWS, AuthorKind: "user", AuthorID: "u_dana",
			Body: "old", CreatedAt: time.Now().Add(-30 * 24 * time.Hour), Trk: store.NewID("trk"),
		}); err != nil {
			t.Fatal(err)
		}
		archiveReads.Store(0)
		if got := send("reply to a root only the archive holds", old); got != http.StatusCreated {
			t.Errorf("reply to an archive-only root = %d, want %d", got, http.StatusCreated)
		}
		if n := archiveReads.Load(); n != 1 {
			t.Errorf("a reply to a root only the archive held read the archive %d times, want 1", n)
		}
	})
}
