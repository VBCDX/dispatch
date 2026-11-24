package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/store"
	"github.com/VBCDX/dispatch/internal/store/storetest"
)

// A reply to a targeted root that is only in the archive (aged out of the
// stream) gets the same checks as one in the stream: the root's audience
// decides who may reply, and the reply inherits it.
func TestReplyToATargetedRootInTheArchive(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		h := seededHarness(t, b)
		ok, err := h.st.ArchiveMessage(context.Background(), store.ArchivedMessage{
			ID: "msg_oldsecret", OrgID: "org_acme", WorkspaceID: relWS, AuthorKind: "user", AuthorID: "u_dana",
			Body: "old", CreatedAt: time.Now().Add(-time.Hour), Trk: "trk_old", StreamSeq: 1,
			To: []store.Recipient{{Kind: "user", ID: "u_mia"}},
		})
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		msgs := "/api/v1/orgs/org_acme/workspaces/" + relWS + "/messages"
		hidden := readAll(t, h.post(h.person("u_ravi"), msgs, map[string]any{"body": "me too", "thread_id": "msg_oldsecret"}, http.StatusNotFound))
		missing := readAll(t, h.post(h.person("u_ravi"), msgs, map[string]any{"body": "me too", "thread_id": "msg_oldnever"}, http.StatusNotFound))
		if hidden != missing {
			t.Fatalf("hidden %s vs missing %s", hidden, missing)
		}
		got := readAll(t, h.post(h.person("u_mia"), msgs, map[string]any{"body": "re", "thread_id": "msg_oldsecret"}, http.StatusCreated))
		if !strings.Contains(got, `"to":[{"kind":"user","id":"u_dana"},{"kind":"user","id":"u_mia"}]`) {
			t.Fatalf("the reply = %s", got)
		}
	})
}
