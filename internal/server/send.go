package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/VBCDX/dispatch/internal/messaging"
)

// publishMessage checks a reply's thread, then publishes m. Every send path
// goes through it (the web app's POST …/messages, an agent's socket and
// POST /agent/v1/messages, the control-plane link's POST …/messages), so none of
// them can store a reply to a message that isn't there.
func (s *Server) publishMessage(ctx context.Context, m messaging.Message) (uint64, error) {
	if err := s.checkThread(ctx, m); err != nil {
		return 0, err
	}
	seq, _, err := s.hub.Publish(ctx, m)
	return seq, err
}

// checkThread refuses a reply whose thread_id names no message of the same
// org and workspace (ErrThreadNotFound), or names a reply rather than the
// thread's first message (ErrThreadNotRoot). The stream is read first, by
// the message's own subject; only a miss there (a message older than the
// stream, or published before per-message subjects, or none at all) reads
// the archive. So a reply to a root sent a moment ago never waits for the
// archiver.
func (s *Server) checkThread(ctx context.Context, m messaging.Message) error {
	if m.ThreadID == "" {
		return nil
	}
	root, found, err := s.hub.Lookup(ctx, m.OrgID, m.WorkspaceID, m.ThreadID)
	if err != nil {
		return err
	}
	parent := root.ThreadID
	if !found {
		parent, found, err = s.store.MessageThreadRoot(ctx, m.OrgID, m.WorkspaceID, m.ThreadID)
		if err != nil {
			return err
		}
	}
	switch {
	case !found:
		return messaging.ErrThreadNotFound
	case parent != "":
		return messaging.ErrThreadNotRoot
	}
	return nil
}

// threadRefusal is a refused thread's HTTP status and error code, or ok
// false when err is not about the thread.
func threadRefusal(err error) (status int, code string, ok bool) {
	switch {
	case errors.Is(err, messaging.ErrThreadNotFound):
		return http.StatusNotFound, "not_found", true
	case errors.Is(err, messaging.ErrThreadNotRoot):
		return http.StatusBadRequest, "invalid", true
	}
	return 0, "", false
}
