package messaging

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/VBCDX/dispatch/internal/bus"
	"github.com/VBCDX/dispatch/internal/store"
)

// waitBound is how long a wait inside one of these tests may take: long
// enough that a loaded runner cannot trip it, short enough that a real hang
// fails as this one test with its own message, rather than at the package
// deadline, which throws away every other test's result.
const waitBound = 2 * time.Minute

// testCtx is the context for a test's waits and for every JetStream call
// made under it. A JetStream request whose context carries no deadline gets
// the client's own five-second default (jetstream.defaultAPITimeout in
// nats.go), which a loaded runner can exceed: a stream create or a publish
// then fails with "context deadline exceeded" and the test reports a broken
// bus. With this deadline the request waits as long as the test may, and a
// call that really hangs still fails here.
func testCtx(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	d := waitBound
	if dl, ok := t.Deadline(); ok {
		if left := time.Until(dl) - time.Second; left < d {
			d = left
		}
	}
	if d < time.Second {
		d = time.Second
	}
	return context.WithTimeout(t.Context(), d)
}

func newHub(t *testing.T) *Hub {
	t.Helper()
	ctx, cancel := testCtx(t)
	t.Cleanup(cancel)
	b, err := bus.Start(ctx, bus.Options{StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return NewHub(b, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func publish(t *testing.T, h *Hub, ws, body string) uint64 {
	t.Helper()
	ctx, cancel := testCtx(t)
	defer cancel()
	m, err := NewMessage("org_1", ws, Author{Kind: "agent", ID: "ag_1", Label: "a"}, body, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	seq, _, err := h.Publish(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

// A feed delivers only its workspace, in order, and resumes after the
// last ack; an ack racing Stop is refused, never a panic.
func TestFeedResumesAfterAckAndSurvivesLateAcks(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	got := make(chan uint64, 10)
	var acked sync.WaitGroup
	f, err := h.Subscribe(ctx, "wm_1", "ws_a", time.Now().Add(-time.Minute), Recipient{Kind: "agent", ID: "ag_1"}, func(seq uint64, _ []byte) { got <- seq }, func(uint64) { acked.Done() })
	if err != nil {
		t.Fatal(err)
	}
	s1 := publish(t, h, "ws_a", "one")
	publish(t, h, "ws_b", "elsewhere")
	s2 := publish(t, h, "ws_a", "two")
	for _, want := range []uint64{s1, s2} {
		select {
		case seq := <-got:
			if seq != want {
				t.Fatalf("delivered %d, want %d", seq, want)
			}
		case <-ctx.Done():
			t.Fatalf("seq %d never delivered: %v", want, ctx.Err())
		}
	}
	acked.Add(1)
	if !f.Ack(s1) {
		t.Fatal("ack refused")
	}
	acked.Wait()
	f.Stop()
	if f.Ack(s2) {
		t.Error("an ack after Stop was accepted")
	}
	f.Stop() // twice is fine

	f, err = h.Subscribe(ctx, "wm_1", "ws_a", time.Time{}, Recipient{Kind: "agent", ID: "ag_1"}, func(seq uint64, _ []byte) { got <- seq }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Stop()
	if f.From != s1+1 {
		t.Errorf("From = %d, want %d", f.From, s1+1)
	}
	select {
	case seq := <-got:
		if seq != s2 {
			t.Errorf("after resume delivered %d, want %d", seq, s2)
		}
	case <-ctx.Done():
		t.Fatalf("seq %d never delivered after resume: %v", s2, ctx.Err())
	}
}

func TestNewMessageValidation(t *testing.T) {
	a := Author{Kind: "agent", ID: "ag_1"}
	for name, tc := range map[string]struct {
		body, thread, payload string
		want                  error
	}{
		"blank":           {body: "  ", want: ErrEmptyBody},
		"too long":        {body: string(make([]byte, MaxBodyBytes+1)), want: ErrBodyTooLong},
		"bad UTF-8":       {body: "\xff", want: ErrBadUTF8},
		"bad thread":      {body: "x", thread: "ws.>", want: ErrBadThread},
		"scalar payload":  {body: "x", payload: "42", want: ErrPayload},
		"invalid payload": {body: "x", payload: "{", want: ErrPayload},
		"ok":              {body: "x", thread: "msg_abc", payload: `{"k":1}`},
	} {
		_, err := NewMessage("o", "w", a, tc.body, []byte(tc.payload), tc.thread, time.Now())
		if err != tc.want {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
}

type archiveFunc func(context.Context, store.ArchivedMessage) (bool, error)

func (f archiveFunc) ArchiveMessage(ctx context.Context, m store.ArchivedMessage) (bool, error) {
	return f(ctx, m)
}

// An archiver consumer made before per-message subjects (one filter,
// ws.*.msg) is updated in place on the next start, and then archives
// messages on both subjects: the ones still on the old subject and the new
// ones.
func TestArchiverUpgradesItsConsumerToPerMessageSubjects(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	if _, err := h.js.CreateConsumer(ctx, bus.MessagesStream, jetstream.ConsumerConfig{
		Durable: archiverName, FilterSubject: "ws.*.msg", AckPolicy: jetstream.AckExplicitPolicy,
	}); err != nil {
		t.Fatal(err)
	}
	old, err := NewMessage("org_1", "ws_a", Author{Kind: "agent", ID: "ag_1", Label: "a"}, "old subject", nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(old)
	if _, err := h.js.Publish(ctx, legacySubject("ws_a"), data); err != nil {
		t.Fatal(err)
	}
	publish(t, h, "ws_a", "new subject")

	got := make(chan string, 4)
	done := make(chan error, 1)
	go func() {
		done <- h.RunArchiver(ctx, archiveFunc(func(_ context.Context, m store.ArchivedMessage) (bool, error) {
			got <- m.Body
			return true, nil
		}))
	}()
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case b := <-got:
			seen[b] = true
		case err := <-done:
			t.Fatalf("archiver stopped: %v", err)
		case <-ctx.Done():
			t.Fatalf("archived %v, want both subjects: %v", seen, ctx.Err())
		}
	}
	if !seen["old subject"] || !seen["new subject"] {
		t.Fatalf("archived %v", seen)
	}
	info, err := h.js.Consumer(ctx, bus.MessagesStream, archiverName)
	if err != nil {
		t.Fatal(err)
	}
	if f := info.CachedInfo().Config.FilterSubjects; !slices.Equal(f, bus.MessageSubjects()) {
		t.Fatalf("archiver filters = %v, want %v", f, bus.MessageSubjects())
	}
}

// When Stop returns, the feed's pull subscription is gone, so the server no
// longer holds a request for it: a Subscribe that resets the consumer right
// after hands every unacked message to the new feed, none to the old one.
func TestStopReleasesThePullSubscription(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	for i := range 200 {
		f, err := h.Subscribe(ctx, "wm_1", "ws_a", time.Now().Add(-time.Minute), Recipient{Kind: "agent", ID: "ag_1"}, func(uint64, []byte) {}, nil)
		if err != nil {
			t.Fatal(err)
		}
		f.Stop()
		select {
		case <-f.cc.Closed():
		default:
			t.Fatalf("stop %d returned with the pull subscription still open", i+1)
		}
	}
}

// consumerReportBound is how long the agent consumer's error report may
// take. The library calls the handler on its own goroutine and a closed
// connection is reported locally, so this bounds a broken wiring, not a slow
// server.
const consumerReportBound = 30 * time.Second

// A closed connection under a live feed is reported on the agent consumer's
// error handler. Closing the bus delivers the library's closed status on the
// consumer's own goroutine, and the handler hands the error to the feed,
// which is what the test waits on: returning as soon as the close returns
// would let that goroutine lose the race with the test binary exiting, which
// is how this arm came out covered on some runs and uncovered on others.
func TestAgentConsumerReportsAClosedConnection(t *testing.T) {
	ctx, cancel := testCtx(t)
	defer cancel()
	b, err := bus.Start(ctx, bus.Options{StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	h := NewHub(b, slog.New(slog.NewTextHandler(io.Discard, nil)))
	f, err := h.Subscribe(ctx, "wm_1", "ws_a", time.Now().Add(-time.Minute), Recipient{Kind: "agent", ID: "ag_1"}, func(uint64, []byte) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Stop()
	b.Close()
	select {
	case err := <-f.errs:
		if err == nil {
			t.Fatal("the agent consumer reported a nil error")
		}
		return
	case <-time.After(consumerReportBound):
		t.Fatal("the closed connection was never reported on the feed")
	}
}
