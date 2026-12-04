package messaging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/VBCDX/dispatch/internal/bus"
	"github.com/VBCDX/dispatch/internal/store"
)

// The malformed input arms: an id that is not one, a stored message that is
// not a message, and a payload that is not JSON. Each must end the call with
// its own error (or, for Lookup, "not found") instead of a zero value that
// looks like success.

func TestPublishRejectsAnInvalidIDOrPayload(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()

	if _, _, err := h.Publish(ctx, Message{ID: "msg_x", WorkspaceID: "ws a", Body: "x"}); err == nil ||
		!strings.Contains(err.Error(), "invalid workspace or message ID") {
		t.Fatalf("Publish with an invalid workspace ID = %v, want the invalid-ID error", err)
	}
	seq, data, err := h.Publish(ctx, Message{ID: "msg_x", WorkspaceID: "ws_a", Body: "x", Payload: json.RawMessage("{")})
	if err == nil {
		t.Fatal("Publish stored a message whose payload is not JSON")
	}
	if seq != 0 || data != nil {
		t.Fatalf("Publish returned %d, %q with the encode error", seq, data)
	}
	if _, found, err := h.Lookup(ctx, "org_1", "ws_a", "msg_x"); err != nil || found {
		t.Fatalf("Lookup after the refused publish = found %v, err %v; want nothing stored", found, err)
	}
}

func TestLookupRejectsAnInvalidID(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	m, found, err := h.Lookup(ctx, "org_1", "ws a", "msg_x")
	if err != nil || found || m.ID != "" {
		t.Fatalf("Lookup with an invalid workspace ID = %+v, %v, %v; want a zero message, false, nil", m, found, err)
	}
}

// The stream is loaded once; if it goes away after that, a lookup reports the
// read failure rather than "not found", which would send the caller to the
// archive for a message that may be there.
func TestLookupReportsAStreamItCannotRead(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	if _, _, err := h.Lookup(ctx, "org_1", "ws_a", "msg_x"); err != nil {
		t.Fatalf("prime the stream: %v", err)
	}
	if err := h.js.DeleteStream(ctx, bus.MessagesStream); err != nil {
		t.Fatalf("delete the messages stream: %v", err)
	}
	_, found, err := h.Lookup(ctx, "org_1", "ws_a", "msg_x")
	if err == nil || !strings.Contains(err.Error(), "messaging: lookup msg_x") {
		t.Fatalf("Lookup on a deleted stream = found %v, err %v; want the lookup error", found, err)
	}
}

func TestLookupReportsAMessageItCannotDecode(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	if _, err := h.js.Publish(ctx, Subject("ws_a", "msg_x"), []byte("{")); err != nil {
		t.Fatalf("store an undecodable message: %v", err)
	}
	_, found, err := h.Lookup(ctx, "org_1", "ws_a", "msg_x")
	if err == nil || !strings.Contains(err.Error(), "messaging: lookup msg_x") {
		t.Fatalf("Lookup of an undecodable message = found %v, err %v; want the lookup error", found, err)
	}
}

func TestHistoryRejectsAnInvalidWorkspace(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	if out, err := h.History(ctx, "ws a", 0, 10); err == nil || !strings.Contains(err.Error(), "invalid workspace ID") {
		t.Fatalf("History with an invalid workspace ID = %v, %v; want the invalid-ID error", out, err)
	}
}

func TestHistoryReportsAMessageItCannotDecode(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	if _, err := h.js.Publish(ctx, Subject("ws_a", "msg_x"), []byte("{")); err != nil {
		t.Fatalf("store an undecodable message: %v", err)
	}
	out, err := h.History(ctx, "ws_a", 0, 10)
	if err == nil || !strings.Contains(err.Error(), "messaging: stored message") {
		t.Fatalf("History over an undecodable message = %v, %v; want the stored-message error", out, err)
	}
}

func TestSubscribeRejectsAnInvalidMembershipOrWorkspace(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	f, err := h.Subscribe(ctx, "wm 1", "ws_a", time.Now(), Recipient{Kind: "agent", ID: "ag_1"}, func(uint64, []byte) {}, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid membership or workspace ID") {
		t.Fatalf("Subscribe with an invalid membership ID = %v, %v; want the invalid-ID error", f, err)
	}
}

func TestAckFloorsSkipsAnInvalidMembershipID(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	got := h.AckFloors(ctx, []string{"wm 1", "wm_none"})
	if _, ok := got["wm 1"]; ok {
		t.Fatalf("AckFloors reported a floor for an invalid membership ID: %v", got)
	}
	if len(got) != 0 {
		t.Fatalf("AckFloors = %v, want nothing for two memberships without a consumer", got)
	}
}

func TestWatchRejectsAnInvalidWorkspace(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	stop, err := h.Watch(ctx, "ws a", func(uint64, []byte) {}, func([]byte) {})
	if err == nil || !strings.Contains(err.Error(), "invalid workspace ID") {
		t.Fatalf("Watch with an invalid workspace ID = %v; want the invalid-ID error", err)
	}
	if stop != nil {
		t.Fatal("Watch returned a stop function with the error")
	}
}

func TestWatchReportsAnEventSubscriptionItCannotMake(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	h.b.Conn().Close()
	if _, err := h.Watch(ctx, "ws_a", func(uint64, []byte) {}, func([]byte) {}); err == nil {
		t.Fatal("Watch subscribed to events on a closed connection")
	}
}

// The events subscription is made before the ordered consumer; when the
// stream cannot be read, the subscription must be released rather than left
// behind for the connection's life.
func TestWatchReportsAStreamItCannotRead(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	if err := h.js.DeleteStream(ctx, bus.MessagesStream); err != nil {
		t.Fatalf("delete the messages stream: %v", err)
	}
	before := h.b.Conn().NumSubscriptions()
	if _, err := h.Watch(ctx, "ws_a", func(uint64, []byte) {}, func([]byte) {}); err == nil {
		t.Fatal("Watch opened an ordered consumer on a deleted stream")
	}
	waitSubscriptions(t, h, before)
}

func TestSubscribeReportsAConsumerItCannotLoad(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	if err := h.js.DeleteStream(ctx, bus.MessagesStream); err != nil {
		t.Fatalf("delete the messages stream: %v", err)
	}
	f, err := h.Subscribe(ctx, "wm_1", "ws_a", time.Now(), Recipient{Kind: "agent", ID: "ag_1"}, func(uint64, []byte) {}, nil)
	if err == nil || !strings.Contains(err.Error(), "messaging: load consumer") {
		t.Fatalf("Subscribe on a deleted stream = %v, %v; want the load error", f, err)
	}
}

// A cumulative ack can cover a lower one that is already queued: the lower one
// must be dropped without a second request and without being announced.
func TestAckLoopSkipsAnAckACumulativeOneAlreadyCovered(t *testing.T) {
	h := newHub(t)
	var requests atomic.Int32
	requestsIn := make(chan *nats.Msg, 8)
	sub, err := h.b.Conn().ChanSubscribe("ackloop.test.>", requestsIn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	go func() {
		for m := range requestsIn {
			requests.Add(1)
			_ = m.Respond([]byte("+ACK"))
		}
	}()

	var announced []uint64
	f := &Feed{
		nc:       h.b.Conn(),
		pending:  map[uint64]string{1: "ackloop.test.1", 2: "ackloop.test.2"},
		targeted: map[uint64]bool{},
		skipped:  map[uint64]string{},
		acks:     make(chan uint64, 2),
		done:     make(chan struct{}),
		onAck:    func(seq uint64) { announced = append(announced, seq) },
		log:      slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	f.acks <- 2
	f.acks <- 1
	close(f.acks)
	f.ackLoop()

	if len(announced) != 1 || announced[0] != 2 {
		t.Fatalf("onAck called with %v, want just 2", announced)
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("%d ack requests reached the server, want 1: the covered ack was sent again", n)
	}
	if len(f.pending) != 0 {
		t.Fatalf("pending after the acks = %v, want empty", f.pending)
	}
}

// An ack the server cannot take is logged and dropped; the loop carries on to
// the next queued ack rather than stopping with the rest unacked.
func TestAckLoopReportsAFailedAckAndCarriesOn(t *testing.T) {
	h := newHub(t)
	h.b.Conn().Close()
	var buf bytes.Buffer
	f := &Feed{
		nc:       h.b.Conn(),
		pending:  map[uint64]string{1: "ackloop.test.1", 2: "ackloop.test.2", 3: "ackloop.test.3"},
		targeted: map[uint64]bool{},
		skipped:  map[uint64]string{},
		acks:     make(chan uint64, 3),
		done:     make(chan struct{}),
		log:      slog.New(slog.NewTextHandler(&buf, nil)),
	}
	f.acks <- 1
	f.acks <- 2
	f.acks <- 3
	close(f.acks)
	f.ackLoop()

	if n := strings.Count(buf.String(), "ack failed"); n != 3 {
		t.Fatalf("logged %d failed acks, want 3: %s", n, buf.String())
	}
	if len(f.pending) != 0 {
		t.Fatalf("pending after the failed acks = %v, want the loop to have moved on", f.pending)
	}
}

// A skipped message that cannot be acked is logged; it is still dropped from
// the skipped set, so the next skip does not ack it again.
func TestAckSkippedReportsAFailedAck(t *testing.T) {
	h := newHub(t)
	h.b.Conn().Close()
	var buf bytes.Buffer
	f := &Feed{
		nc:       h.b.Conn(),
		pending:  map[uint64]string{},
		targeted: map[uint64]bool{},
		skipped:  map[uint64]string{1: "ackloop.test.1", 2: "ackloop.test.2"},
		acks:     make(chan uint64, 1),
		done:     make(chan struct{}),
		log:      slog.New(slog.NewTextHandler(&buf, nil)),
	}
	f.ackSkipped()
	if !strings.Contains(buf.String(), "ack of a skipped message failed") {
		t.Fatalf("no failed-skip warning: %s", buf.String())
	}
	if len(f.skipped) != 0 {
		t.Fatalf("skipped after the failed ack = %v, want both dropped", f.skipped)
	}
}

// Stop bounds its wait for the pull subscription: a delivery that never
// confirms closure is reported, and Stop still returns with delivery over.
func TestStopReportsAPullSubscriptionThatStaysOpen(t *testing.T) {
	var buf bytes.Buffer
	cc := &fakeConsumeContext{closed: make(chan struct{})}
	f := &Feed{
		cc:       cc,
		pending:  map[uint64]string{},
		targeted: map[uint64]bool{},
		skipped:  map[uint64]string{},
		acks:     make(chan uint64),
		done:     make(chan struct{}),
		log:      slog.New(slog.NewTextHandler(&buf, nil)),
	}
	go f.ackLoop()
	start := time.Now()
	f.Stop()
	if waited := time.Since(start); waited < feedStopWait {
		t.Fatalf("Stop returned after %s, before the %s bound", waited, feedStopWait)
	}
	if !strings.Contains(buf.String(), "pull subscription is still open") {
		t.Fatalf("no warning about the open pull subscription: %s", buf.String())
	}
	if !f.stopped {
		t.Fatal("Stop returned with the feed still accepting acks")
	}
}

// A message the archiver cannot decode is dropped, not retried forever: it is
// terminated on the stream and never reaches the store.
func TestArchiverDropsAMessageItCannotDecode(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	bad, err := h.js.Publish(ctx, Subject("ws_a", "msg_bad"), []byte("{"))
	if err != nil {
		t.Fatalf("store an undecodable message: %v", err)
	}
	publish(t, h, "ws_a", "good")

	archived := make(chan string, 4)
	done := make(chan error, 1)
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		done <- h.RunArchiver(runCtx, archiveFunc(func(_ context.Context, m store.ArchivedMessage) (bool, error) {
			archived <- m.Body
			return true, nil
		}))
	}()
	select {
	case body := <-archived:
		if body != "good" {
			t.Fatalf("archived %q, want only the decodable message", body)
		}
	case err := <-done:
		t.Fatalf("archiver stopped: %v", err)
	case <-ctx.Done():
		t.Fatal("the archiver never archived the decodable message")
	}
	// Term is terminal: the archiver's consumer must move its floor past the
	// undecodable message without a redelivery.
	deadline := time.Now().Add(30 * time.Second)
	for {
		c, err := h.js.Consumer(ctx, bus.MessagesStream, archiverName)
		if err != nil {
			t.Fatalf("read the archiver consumer: %v", err)
		}
		info := c.CachedInfo()
		if info.AckFloor.Stream >= bad.Sequence && info.NumAckPending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("archiver ack floor = %d (pending %d), want it past the undecodable message %d",
				info.AckFloor.Stream, info.NumAckPending, bad.Sequence)
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("RunArchiver returned %v after the context ended", err)
	}
	select {
	case body := <-archived:
		t.Fatalf("archived %q as well as the decodable message", body)
	default:
	}
}

// The remaining arms are failures of the JetStream client that the server in
// a test never produces on demand: a fetch that errors, a message without
// metadata, a batch that reports an error, a consumer that cannot be created,
// a handler that cannot be attached. A wrapper around the hub's JetStream
// injects them where the call is made, and the real bus still carries the
// event subscription in Watch.

func TestHistoryReportsAFetchThatFails(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	sentinel := errors.New("fetch failed")
	h.js = fakeJS{JetStream: h.js, createConsumer: func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error) {
		return fakeConsumer{info: &jetstream.ConsumerInfo{NumPending: 1},
			fetch: func(int, ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
				return nil, sentinel
			}}, nil
	}}
	if _, err := h.History(ctx, "ws_a", 0, 10); !errors.Is(err, sentinel) {
		t.Fatalf("History = %v, want the fetch error", err)
	}
}

func TestHistoryReportsAMessageWithoutMetadata(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	sentinel := errors.New("no metadata")
	h.js = fakeJS{JetStream: h.js, createConsumer: func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error) {
		return fakeConsumer{info: &jetstream.ConsumerInfo{NumPending: 1},
			fetch: func(int, ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
				return fakeBatch{msgs: []jetstream.Msg{&fakeMsg{metaErr: sentinel}}}, nil
			}}, nil
	}}
	if _, err := h.History(ctx, "ws_a", 0, 10); !errors.Is(err, sentinel) {
		t.Fatalf("History = %v, want the metadata error", err)
	}
}

func TestHistoryReportsAFetchBatchError(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	sentinel := errors.New("batch failed")
	h.js = fakeJS{JetStream: h.js, createConsumer: func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error) {
		return fakeConsumer{info: &jetstream.ConsumerInfo{NumPending: 1},
			fetch: func(int, ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
				return fakeBatch{msgs: []jetstream.Msg{&fakeMsg{data: []byte(`{}`)}}, err: sentinel}, nil
			}}, nil
	}}
	if _, err := h.History(ctx, "ws_a", 0, 10); !errors.Is(err, sentinel) {
		t.Fatalf("History = %v, want the batch error", err)
	}
}

// A fetch that returns nothing while the consumer says messages are pending
// ends the history rather than spinning: the caller pages from what it got.
func TestHistoryStopsAtAnEmptyFetch(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	fetches := 0
	h.js = fakeJS{JetStream: h.js, createConsumer: func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error) {
		return fakeConsumer{info: &jetstream.ConsumerInfo{NumPending: 5},
			fetch: func(int, ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
				fetches++
				return fakeBatch{}, nil
			}}, nil
	}}
	out, err := h.History(ctx, "ws_a", 0, 10)
	if err != nil || len(out) != 0 {
		t.Fatalf("History over an empty fetch = %v, %v; want nothing and no error", out, err)
	}
	if fetches != 1 {
		t.Fatalf("%d fetches, want one: an empty batch must end the loop", fetches)
	}
}

func TestSubscribeReportsAConsumerItCannotCreate(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	sentinel := errors.New("cannot create")
	h.js = fakeJS{JetStream: h.js,
		consumer: func(context.Context, string, string) (jetstream.Consumer, error) {
			return nil, jetstream.ErrConsumerNotFound
		},
		createConsumer: func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error) {
			return nil, sentinel
		}}
	f, err := h.Subscribe(ctx, "wm_1", "ws_a", time.Now(), Recipient{Kind: "agent", ID: "ag_1"}, func(uint64, []byte) {}, nil)
	if err == nil || !strings.Contains(err.Error(), "messaging: create consumer") || !errors.Is(err, sentinel) {
		t.Fatalf("Subscribe = %v, %v; want the create error", f, err)
	}
}

func TestSubscribeReportsAMessageWithoutMetadata(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	var buf bytes.Buffer
	h.log = slog.New(slog.NewTextHandler(&buf, nil))
	h.js = fakeJS{JetStream: h.js,
		consumer: func(context.Context, string, string) (jetstream.Consumer, error) {
			return nil, jetstream.ErrConsumerNotFound
		},
		createConsumer: func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error) {
			return fakeConsumer{info: &jetstream.ConsumerInfo{}, consume: func(h jetstream.MessageHandler, _ ...jetstream.PullConsumeOpt) (jetstream.ConsumeContext, error) {
				h(&fakeMsg{metaErr: errors.New("no metadata")})
				return closedConsumeContext(), nil
			}}, nil
		}}
	delivered := make(chan uint64, 1)
	f, err := h.Subscribe(ctx, "wm_1", "ws_a", time.Now(), Recipient{Kind: "agent", ID: "ag_1"},
		func(seq uint64, _ []byte) { delivered <- seq }, nil)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	f.Stop()
	if !strings.Contains(buf.String(), "message without metadata") {
		t.Fatalf("no warning for the message without metadata: %s", buf.String())
	}
	select {
	case seq := <-delivered:
		t.Fatalf("delivered %d, a message with no metadata", seq)
	default:
	}
}

func TestSubscribeReportsAConsumerItCannotConsume(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	sentinel := errors.New("cannot consume")
	h.js = fakeJS{JetStream: h.js,
		consumer: func(context.Context, string, string) (jetstream.Consumer, error) {
			return nil, jetstream.ErrConsumerNotFound
		},
		createConsumer: func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error) {
			return fakeConsumer{info: &jetstream.ConsumerInfo{}, consume: func(jetstream.MessageHandler, ...jetstream.PullConsumeOpt) (jetstream.ConsumeContext, error) {
				return nil, sentinel
			}}, nil
		}}
	f, err := h.Subscribe(ctx, "wm_1", "ws_a", time.Now(), Recipient{Kind: "agent", ID: "ag_1"}, func(uint64, []byte) {}, nil)
	if err == nil || !strings.Contains(err.Error(), "messaging: consume") || !errors.Is(err, sentinel) {
		t.Fatalf("Subscribe = %v, %v; want the consume error", f, err)
	}
}

func TestWatchReportsAMessageWithoutMetadata(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	h.js = fakeJS{JetStream: h.js, ordered: func(context.Context, string, jetstream.OrderedConsumerConfig) (jetstream.Consumer, error) {
		return fakeConsumer{info: &jetstream.ConsumerInfo{}, consume: func(h jetstream.MessageHandler, _ ...jetstream.PullConsumeOpt) (jetstream.ConsumeContext, error) {
			h(&fakeMsg{metaErr: errors.New("no metadata")})
			return closedConsumeContext(), nil
		}}, nil
	}}
	got := make(chan uint64, 1)
	stop, err := h.Watch(ctx, "ws_a", func(seq uint64, _ []byte) { got <- seq }, func([]byte) {})
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	stop()
	select {
	case seq := <-got:
		t.Fatalf("watched %d, a message with no metadata", seq)
	default:
	}
}

func TestWatchReportsAConsumerItCannotConsume(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	sentinel := errors.New("cannot consume")
	h.js = fakeJS{JetStream: h.js, ordered: func(context.Context, string, jetstream.OrderedConsumerConfig) (jetstream.Consumer, error) {
		return fakeConsumer{info: &jetstream.ConsumerInfo{}, consume: func(jetstream.MessageHandler, ...jetstream.PullConsumeOpt) (jetstream.ConsumeContext, error) {
			return nil, sentinel
		}}, nil
	}}
	before := h.b.Conn().NumSubscriptions()
	if _, err := h.Watch(ctx, "ws_a", func(uint64, []byte) {}, func([]byte) {}); !errors.Is(err, sentinel) {
		t.Fatalf("Watch = %v, want the consume error", err)
	}
	waitSubscriptions(t, h, before)
}

func TestArchiverReportsAMessageWithoutMetadata(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	msg := &fakeMsg{metaErr: errors.New("no metadata")}
	h.js = fakeJS{JetStream: h.js,
		createOrUpdateConsumer: func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error) {
			return fakeConsumer{info: &jetstream.ConsumerInfo{}, consume: func(h jetstream.MessageHandler, _ ...jetstream.PullConsumeOpt) (jetstream.ConsumeContext, error) {
				h(msg)
				return closedConsumeContext(), nil
			}}, nil
		}}
	archived := make(chan string, 1)
	done := make(chan error, 1)
	runCtx, stop := context.WithCancel(ctx)
	go func() {
		done <- h.RunArchiver(runCtx, archiveFunc(func(context.Context, store.ArchivedMessage) (bool, error) {
			archived <- "archived"
			return true, nil
		}))
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !msg.terminated.Load() {
		if time.Now().After(deadline) {
			stop()
			t.Fatal("the archiver never terminated the message without metadata")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("RunArchiver returned %v", err)
	}
	select {
	case <-archived:
		t.Fatal("a message without metadata was archived")
	default:
	}
}

func TestArchiverReportsAConsumerItCannotConsume(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	sentinel := errors.New("cannot consume")
	h.js = fakeJS{JetStream: h.js,
		createOrUpdateConsumer: func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error) {
			return fakeConsumer{info: &jetstream.ConsumerInfo{}, consume: func(jetstream.MessageHandler, ...jetstream.PullConsumeOpt) (jetstream.ConsumeContext, error) {
				return nil, sentinel
			}}, nil
		}}
	if err := h.RunArchiver(ctx, archiveFunc(func(context.Context, store.ArchivedMessage) (bool, error) { return true, nil })); !errors.Is(err, sentinel) {
		t.Fatalf("RunArchiver = %v, want the consume error", err)
	}
}

// fakeJS is the hub's JetStream with the calls a test must fail replaced.
// Every other method is the real client's, so a test that does not override a
// call still gets the server's answer.
type fakeJS struct {
	jetstream.JetStream
	consumer               func(context.Context, string, string) (jetstream.Consumer, error)
	createConsumer         func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error)
	createOrUpdateConsumer func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error)
	ordered                func(context.Context, string, jetstream.OrderedConsumerConfig) (jetstream.Consumer, error)
}

func (f fakeJS) Consumer(ctx context.Context, stream, name string) (jetstream.Consumer, error) {
	if f.consumer != nil {
		return f.consumer(ctx, stream, name)
	}
	return f.JetStream.Consumer(ctx, stream, name)
}

func (f fakeJS) CreateConsumer(ctx context.Context, stream string, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if f.createConsumer != nil {
		return f.createConsumer(ctx, stream, cfg)
	}
	return f.JetStream.CreateConsumer(ctx, stream, cfg)
}

func (f fakeJS) CreateOrUpdateConsumer(ctx context.Context, stream string, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if f.createOrUpdateConsumer != nil {
		return f.createOrUpdateConsumer(ctx, stream, cfg)
	}
	return f.JetStream.CreateOrUpdateConsumer(ctx, stream, cfg)
}

func (f fakeJS) OrderedConsumer(ctx context.Context, stream string, cfg jetstream.OrderedConsumerConfig) (jetstream.Consumer, error) {
	if f.ordered != nil {
		return f.ordered(ctx, stream, cfg)
	}
	return f.JetStream.OrderedConsumer(ctx, stream, cfg)
}

// fakeConsumer is one consumer whose delivery a test drives: Fetch answers
// with a batch the test built, Consume calls the handler the test wants.
type fakeConsumer struct {
	jetstream.Consumer
	info    *jetstream.ConsumerInfo
	fetch   func(int, ...jetstream.FetchOpt) (jetstream.MessageBatch, error)
	consume func(jetstream.MessageHandler, ...jetstream.PullConsumeOpt) (jetstream.ConsumeContext, error)
}

func (c fakeConsumer) CachedInfo() *jetstream.ConsumerInfo { return c.info }

func (c fakeConsumer) Fetch(batch int, opts ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
	return c.fetch(batch, opts...)
}

func (c fakeConsumer) Consume(h jetstream.MessageHandler, opts ...jetstream.PullConsumeOpt) (jetstream.ConsumeContext, error) {
	return c.consume(h, opts...)
}

// fakeBatch is a finished fetch: its messages, then its error.
type fakeBatch struct {
	msgs []jetstream.Msg
	err  error
}

func (b fakeBatch) Messages() <-chan jetstream.Msg {
	ch := make(chan jetstream.Msg, len(b.msgs))
	for _, m := range b.msgs {
		ch <- m
	}
	close(ch)
	return ch
}

func (b fakeBatch) Error() error { return b.err }

// fakeMsg is a delivered message. The methods a handler that fails before it
// uses the message does not reach are the real client's would-be methods and
// are never called.
type fakeMsg struct {
	jetstream.Msg
	data       []byte
	metaErr    error
	terminated atomic.Bool
}

func (m *fakeMsg) Metadata() (*jetstream.MsgMetadata, error) {
	if m.metaErr != nil {
		return nil, m.metaErr
	}
	return &jetstream.MsgMetadata{}, nil
}

func (m *fakeMsg) Data() []byte         { return m.data }
func (m *fakeMsg) Headers() nats.Header { return nats.Header{} }
func (m *fakeMsg) Term() error          { m.terminated.Store(true); return nil }

// fakeConsumeContext is a subscription that never confirms closure, for the
// Stop bound, or one that is already closed.
type fakeConsumeContext struct{ closed chan struct{} }

func closedConsumeContext() *fakeConsumeContext {
	c := &fakeConsumeContext{closed: make(chan struct{})}
	close(c.closed)
	return c
}

func (c *fakeConsumeContext) Stop()                   {}
func (c *fakeConsumeContext) Drain()                  {}
func (c *fakeConsumeContext) Closed() <-chan struct{} { return c.closed }

// waitSubscriptions waits for the count to fall back to before: the failed
// watch's event subscription is unsubscribed asynchronously, so the count is
// still up the moment Watch returns.
func waitSubscriptions(t *testing.T, h *Hub, before int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for h.b.Conn().NumSubscriptions() > before {
		if time.Now().After(deadline) {
			t.Fatalf("%d subscriptions left behind after the failed watch", h.b.Conn().NumSubscriptions()-before)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
