package bus

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// waitBound is how long a wait inside one of these tests may take: long
// enough that a loaded runner cannot trip it, short enough that a real hang
// fails as this one test with its own message, rather than at the package
// deadline, which throws away every other test's result.
const waitBound = 2 * time.Minute

// testCtx is the context for a test's waits and for every JetStream call
// made under it. A JetStream request whose context carries no deadline gets
// the client's own five-second default (jetstream.defaultAPITimeout in
// nats.go), which a loaded runner can exceed: a stream create then fails
// with "context deadline exceeded" and the test reports a broken bus. With
// this deadline the request waits as long as the test may, and a call that
// really hangs still fails here.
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

func TestPublishGoesThroughJetStream(t *testing.T) {
	ctx, cancel := testCtx(t)
	defer cancel()
	b, err := Start(ctx, Options{StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Ready(); err != nil {
		t.Fatalf("Ready: %v", err)
	}

	sub, err := b.Conn().SubscribeSync(SubjectPrefix + "u.user-1.room")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(ctx, SubjectPrefix+"u.user-1.room", []byte(`"hi"`)); err != nil {
		t.Fatal(err)
	}
	msg, err := sub.NextMsg(waitBound)
	if err != nil || string(msg.Data) != `"hi"` {
		t.Fatalf("subscriber got %v, %v", msg, err)
	}

	stream, err := b.js.Stream(ctx, proofStream)
	if err != nil {
		t.Fatal(err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 1 {
		t.Fatalf("stream holds %d messages, want 1: the publish must be stored by JetStream", info.State.Msgs)
	}

	// Subjects outside the per-user space are not captured: Publish waits
	// for a stream ack, so it fails rather than silently dropping. The
	// stream's own refusal is the assertion: any other error (a deadline,
	// a closed connection) is a broken harness, not the property.
	if err := b.Publish(ctx, SubjectPrefix+"sys.something", nil); !errors.Is(err, jetstream.ErrNoStreamResponse) {
		t.Fatalf("publish to a subject no stream captures = %v, want %v", err, jetstream.ErrNoStreamResponse)
	}
}

func TestStreamSurvivesRestart(t *testing.T) {
	ctx, cancel := testCtx(t)
	defer cancel()
	dir := t.TempDir()
	b, err := Start(ctx, Options{StoreDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(ctx, SubjectPrefix+"u.user-1.room", []byte(`1`)); err != nil {
		t.Fatal(err)
	}
	b.Close()

	b, err = Start(ctx, Options{StoreDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	stream, err := b.js.Stream(ctx, proofStream)
	if err != nil {
		t.Fatal(err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 1 {
		t.Fatalf("after restart the stream holds %d messages, want 1 (file-backed)", info.State.Msgs)
	}
}
