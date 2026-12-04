package bus

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// The bus's own shape: the accessors the process reads it through, the
// subjects it publishes on, the three ways Ready can find it unusable, and
// the two ways Start can fail while building it. Every case here observes
// the real embedded server; none of them mocks one.

// r2Logger records every line the embedded server writes. Start installs it
// with SetLoggerV2 when Options.Logger is set, so a line arriving proves the
// server logs where the caller asked it to.
type r2Logger struct {
	mu    sync.Mutex
	lines []string
}

func (l *r2Logger) add(format string, v ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, v...))
}

func (l *r2Logger) Noticef(format string, v ...any) { l.add(format, v...) }
func (l *r2Logger) Warnf(format string, v ...any)   { l.add(format, v...) }
func (l *r2Logger) Errorf(format string, v ...any)  { l.add(format, v...) }
func (l *r2Logger) Fatalf(format string, v ...any)  { l.add(format, v...) }
func (l *r2Logger) Debugf(format string, v ...any)  { l.add(format, v...) }
func (l *r2Logger) Tracef(format string, v ...any)  { l.add(format, v...) }

func (l *r2Logger) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func TestStartLogsToTheCallersLogger(t *testing.T) {
	ctx, cancel := testCtx(t)
	defer cancel()
	lg := &r2Logger{}
	b, err := Start(ctx, Options{StoreDir: t.TempDir(), Logger: lg})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	got := lg.text()
	if got == "" {
		t.Fatal("no log lines: Start did not install Options.Logger")
	}
	// The startup lines name the server and say JetStream came up, so a
	// line reaching the logger is this server's, not some other one's.
	if !strings.Contains(got, "dispatch") || !strings.Contains(got, "JetStream") {
		t.Fatalf("logger lines do not describe this server:\n%s", got)
	}
}

// TestAccessorsAndSubjects: the process reads the bus through these, and
// other packages publish on the subjects they name, so the values are part
// of the interface, not an implementation detail.
func TestAccessorsAndSubjects(t *testing.T) {
	ctx, cancel := testCtx(t)
	defer cancel()
	b, err := Start(ctx, Options{StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	if b.Conn() == nil {
		t.Fatal("Conn() = nil")
	}
	if b.JetStream() == nil {
		t.Fatal("JetStream() = nil")
	}
	// The returned context really is the bus's: a stream goes through it.
	if _, err := b.JetStream().Stream(ctx, MessagesStream); err != nil {
		t.Fatalf("JetStream().Stream(%s): %v", MessagesStream, err)
	}

	if got, want := fmt.Sprint(MessageSubjects()), "[ws.*.msg ws.*.msg.*]"; got != want {
		t.Fatalf("MessageSubjects() = %s, want %s", got, want)
	}
	if got, want := SessionRevokedSubject("h_abc"), "dispatch.sys.session.h_abc.revoked"; got != want {
		t.Fatalf("SessionRevokedSubject = %q, want %q", got, want)
	}
	// It sits outside the per-user capture: ws.> and dispatch.u.> streams
	// must not take it, or a client could publish its own revocation.
	if strings.Contains(AccessChangedSubject, "revoked") || strings.HasPrefix(AccessChangedSubject, "ws.") {
		t.Fatalf("AccessChangedSubject = %q is inside a stream's subjects", AccessChangedSubject)
	}
}

// TestReadyReportsWhichPartIsUnusable covers the three branches of Ready:
// each is a different way for the bus to be up but useless.
func TestReadyReportsWhichPartIsUnusable(t *testing.T) {
	ctx, cancel := testCtx(t)
	defer cancel()

	t.Run("server not running", func(t *testing.T) {
		// NewServer only builds it; nothing is started, so Running is false.
		ns, err := server.NewServer(&server.Options{
			ServerName: "dispatch", DontListen: true, JetStream: true,
			StoreDir: t.TempDir(), NoSigs: true, NoLog: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		b := &Bus{ns: ns}
		if err := b.Ready(); err == nil || !strings.Contains(err.Error(), "server not running") {
			t.Fatalf("Ready = %v, want a server-not-running error", err)
		}
	})

	t.Run("connection closed", func(t *testing.T) {
		b, err := Start(ctx, Options{StoreDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		if err := b.Ready(); err != nil {
			t.Fatalf("Ready before the close = %v", err)
		}
		b.nc.Close()
		err = b.Ready()
		if err == nil || !strings.Contains(err.Error(), "bus: connection") {
			t.Fatalf("Ready after closing the connection = %v, want a connection error", err)
		}
		// The connection's own state is in the message: a caller can tell a
		// closed connection from a reconnecting one.
		if !strings.Contains(err.Error(), b.nc.Status().String()) {
			t.Fatalf("Ready = %v, want it to name the connection status %q", err, b.nc.Status())
		}
	})

	t.Run("jetstream disabled", func(t *testing.T) {
		// A server with JetStream off is a server whose streams cannot be
		// written: Ready must refuse it rather than let the first publish
		// fail.
		ns, err := server.NewServer(&server.Options{
			ServerName: "dispatch", DontListen: true, NoSigs: true,
			NoLog: true, StoreDir: t.TempDir(),
		})
		if err != nil {
			t.Fatal(err)
		}
		ns.Start()
		defer ns.Shutdown()
		if !ns.ReadyForConnections(waitBound) {
			t.Fatal("the server never became ready")
		}
		nc, err := nats.Connect("", nats.InProcessServer(ns))
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		b := &Bus{ns: ns, nc: nc}
		if err := b.Ready(); err == nil || !strings.Contains(err.Error(), "JetStream not enabled") {
			t.Fatalf("Ready = %v, want a JetStream-not-enabled error", err)
		}
	})
}

// TestStartRefusesAStreamItCannotOwn: the streams are named constants, so a
// stream left in the store directory by another configuration that already
// claims their subjects must be reported, not silently replaced.
func TestStartRefusesAStreamItCannotOwn(t *testing.T) {
	ctx, cancel := testCtx(t)
	defer cancel()
	for _, c := range []struct {
		name    string
		victim  string // the stream Start must create, deleted to make room
		subject string // the subject the leftover stream claims
		want    string // the error Start must report
	}{
		{"the proof stream's subjects are taken", proofStream, proofSubjects, "create stream"},
		{"the messages stream's subjects are taken", MessagesStream, messagesSubjects, "create messages stream"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			b, err := Start(ctx, Options{StoreDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			// Free the subject space, then claim it from a stream of
			// another name, as an older configuration would have.
			if err := b.JetStream().DeleteStream(ctx, c.victim); err != nil {
				t.Fatal(err)
			}
			if _, err := b.JetStream().CreateStream(ctx, jetstream.StreamConfig{
				Name:     "LEFTOVER",
				Subjects: []string{c.subject},
				Storage:  jetstream.FileStorage,
			}); err != nil {
				t.Fatal(err)
			}
			b.Close()

			// The leftover stream is file-backed, so the restart sees it.
			_, err = Start(ctx, Options{StoreDir: dir})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Start = %v, want a %q error", err, c.want)
			}
		})
	}
}
