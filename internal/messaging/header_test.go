package messaging

import (
	"bytes"
	"testing"
	"time"
)

// A listener call's client address travels only in the stream header: the
// Author.From field is json:"-", so the archiver reads it from
// authorFromHeader, and nothing else carries it. A publish that drops the
// header loses the address from the archive while the message still looks
// intact, and one that puts it in the body leaks it to every agent and the
// web app. This pins both halves.
func TestPublishCarriesTheAuthorFromOnlyInTheStreamHeader(t *testing.T) {
	t.Parallel()
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()

	const from = "203.0.113.9"
	m, err := NewMessage("org_1", "ws_1", Author{Kind: "listener", ID: "ls_1", Label: "listener", From: from}, "hi", nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.Publish(ctx, m); err != nil {
		t.Fatal(err)
	}

	st, err := h.stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := st.GetLastMsgForSubject(ctx, Subject("ws_1", m.ID))
	if err != nil {
		t.Fatal(err)
	}
	if got := raw.Header.Get(authorFromHeader); got != from {
		t.Errorf("stream header %s = %q, want %q: it is the archiver's only copy of the client address", authorFromHeader, got, from)
	}
	if bytes.Contains(raw.Data, []byte(from)) {
		t.Errorf("the message body carries %q; Author.From is json:\"-\" and must stay out of what agents and the web app receive", from)
	}
}
