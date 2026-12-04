package bus

import (
	"errors"
	"strings"
	"testing"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Start's three construction failures, which no value of its inputs produces:
// the options are a literal except for the store directory and the logger, and
// each constructor books a refusal only for an option this call never sets (the
// attempts are in docs/coverage-arms.tsv). Each test replaces the one
// constructor with a failure and checks the cleanup Start owes the step before
// it — the server it started is stopped, the connection it opened is closed —
// because a failure that leaves either behind holds the store directory and the
// process's goroutines for the rest of its life.

func TestStartReportsAFailedServerConstructor(t *testing.T) {
	boom := errors.New("construction refused")
	saved := newServer
	newServer = func(*server.Options) (*server.Server, error) { return nil, boom }
	t.Cleanup(func() { newServer = saved })

	ctx, cancel := testCtx(t)
	defer cancel()
	b, err := Start(ctx, Options{StoreDir: t.TempDir()})
	if b != nil {
		t.Fatalf("Start = %+v, want a nil bus", b)
	}
	if !errors.Is(err, boom) {
		t.Fatalf("Start error = %v, want it to carry %v", err, boom)
	}
	if !strings.Contains(err.Error(), "create server") {
		t.Fatalf("Start error = %q, want it to name the step that failed", err)
	}
}

func TestStartStopsTheServerWhenTheConnectionFails(t *testing.T) {
	boom := errors.New("connect refused")
	saved := connectInProcess
	var built *server.Server
	connectInProcess = func(ns *server.Server) (*nats.Conn, error) {
		built = ns
		return nil, boom
	}
	t.Cleanup(func() { connectInProcess = saved })

	ctx, cancel := testCtx(t)
	defer cancel()
	b, err := Start(ctx, Options{StoreDir: t.TempDir()})
	if b != nil {
		t.Fatalf("Start = %+v, want a nil bus", b)
	}
	if !errors.Is(err, boom) {
		t.Fatalf("Start error = %v, want it to carry %v", err, boom)
	}
	if !strings.Contains(err.Error(), "in-process connect") {
		t.Fatalf("Start error = %q, want it to name the step that failed", err)
	}
	if built == nil {
		t.Fatal("Start never handed a built server to the connection step")
	}
	if built.Running() {
		t.Fatal("Start left the embedded server running after the connection failed")
	}
}

func TestStartClosesTheConnectionWhenJetStreamFails(t *testing.T) {
	boom := errors.New("jetstream refused")
	savedConnect, savedJetStream := connectInProcess, newJetStream
	var built *server.Server
	var opened *nats.Conn
	connectInProcess = func(ns *server.Server) (*nats.Conn, error) {
		built = ns
		nc, err := savedConnect(ns)
		opened = nc
		return nc, err
	}
	newJetStream = func(nc *nats.Conn, _ ...jetstream.JetStreamOpt) (jetstream.JetStream, error) {
		return nil, boom
	}
	t.Cleanup(func() {
		connectInProcess, newJetStream = savedConnect, savedJetStream
	})

	ctx, cancel := testCtx(t)
	defer cancel()
	b, err := Start(ctx, Options{StoreDir: t.TempDir()})
	if b != nil {
		t.Fatalf("Start = %+v, want a nil bus", b)
	}
	if !errors.Is(err, boom) {
		t.Fatalf("Start error = %v, want it to carry %v", err, boom)
	}
	if !strings.Contains(err.Error(), "jetstream") {
		t.Fatalf("Start error = %q, want it to name the step that failed", err)
	}
	if opened == nil {
		t.Fatal("Start never opened a connection to close")
	}
	if !opened.IsClosed() {
		t.Fatal("Start left the in-process connection open after the JetStream step failed")
	}
	if built == nil {
		t.Fatal("Start never handed a built server to the connection step")
	}
	if built.Running() {
		t.Fatal("Start left the embedded server running after the JetStream step failed")
	}
}
