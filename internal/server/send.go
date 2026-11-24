package server

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/VBCDX/dispatch/internal/messaging"
	"github.com/VBCDX/dispatch/internal/store"
)

// publishMessage checks a reply's thread, then publishes m. Every send path
// goes through it (the web app's POST …/messages, an agent's socket and
// POST /agent/v1/messages, the control-plane link's POST …/messages, a
// listener call), so none of them can store a reply to a message that
// isn't there, or one its author may not read. A reply
// takes its thread's audience: m.To is set from the root.
func (s *Server) publishMessage(ctx context.Context, m *messaging.Message) (uint64, error) {
	if err := s.checkThread(ctx, m); err != nil {
		return 0, err
	}
	seq, _, err := s.hub.Publish(ctx, *m)
	return seq, err
}

// checkThread refuses a reply whose thread_id names no message of the same
// org and workspace that the reply's author may read (ErrThreadNotFound:
// a targeted root outside the author's audience looks exactly like a
// missing one), or names a reply rather than the thread's first message
// (ErrThreadNotRoot), or carries its own to list (ErrReplyTo). The stream
// is read first, by the message's own subject; only a miss there (a
// message older than the stream, or published before per-message
// subjects, or none at all) reads the archive. So a reply to a root sent a
// moment ago never waits for the archiver.
func (s *Server) checkThread(ctx context.Context, m *messaging.Message) error {
	if m.ThreadID == "" {
		return nil
	}
	if m.To != nil {
		return messaging.ErrReplyTo
	}
	root, found, err := s.hub.Lookup(ctx, m.OrgID, m.WorkspaceID, m.ThreadID)
	if err != nil {
		return err
	}
	t := store.ThreadRoot{Parent: root.ThreadID, Author: store.Recipient{Kind: root.Author.Kind, ID: root.Author.ID}, To: root.To}
	if !found {
		t, found, err = s.store.MessageThreadRoot(ctx, m.OrgID, m.WorkspaceID, m.ThreadID)
		if err != nil {
			return err
		}
	}
	switch {
	case !found:
		return messaging.ErrThreadNotFound
	case !threadVisible(t, m.Author):
		return messaging.ErrThreadNotFound
	case t.Parent != "":
		return messaging.ErrThreadNotRoot
	}
	m.To = replyAudience(t)
	return nil
}

// threadVisible reports whether author may read the thread's root.
func threadVisible(t store.ThreadRoot, author messaging.Author) bool {
	root := messaging.Message{Author: messaging.Author{Kind: t.Author.Kind, ID: t.Author.ID}, To: t.To}
	return root.VisibleTo(author.Kind, author.ID)
}

// replyAudience is a reply's To: nil in a workspace-wide thread, else the
// root's author plus the root's recipients. Never wider than the root's,
// and never empty: an empty To would not survive the stream's JSON and
// the reply would read as workspace-wide.
func replyAudience(t store.ThreadRoot) []messaging.Recipient {
	if t.To == nil {
		return nil
	}
	out := []messaging.Recipient{t.Author}
	for _, r := range t.To {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// threadRefusal is a refused thread's HTTP status and error code, or ok
// false when err is not about the thread.
func threadRefusal(err error) (status int, code string, ok bool) {
	switch {
	case errors.Is(err, messaging.ErrThreadNotFound):
		return http.StatusNotFound, "not_found", true
	case errors.Is(err, messaging.ErrThreadNotRoot), errors.Is(err, messaging.ErrReplyTo):
		return http.StatusBadRequest, "invalid", true
	}
	return 0, "", false
}
