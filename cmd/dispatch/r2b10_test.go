package main

// Rows for the command's env-file check, its help and the demo agent.
// Every wait is bounded by a context with a timeout, and each row names the
// line it covers.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// r2b10AgentHandler is the fake agent-protocol server's handler: one call of
// handle per connection, conn is 1 for the first.
func r2b10AgentHandler(t *testing.T, handle func(ctx context.Context, c *websocket.Conn, conn int)) http.Handler {
	var n atomic.Int32
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/ws" {
			http.NotFound(w, r)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("r2b10: accept: %v", err)
			return
		}
		defer c.CloseNow()
		handle(r.Context(), c, int(n.Add(1)))
	})
}

// r2b10AgentServer is a fake agent-protocol server. The port is httptest's,
// never fixed.
func r2b10AgentServer(t *testing.T, handle func(ctx context.Context, c *websocket.Conn, conn int)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(r2b10AgentHandler(t, handle))
	t.Cleanup(srv.Close)
	return srv
}

// r2b10Kill is the TCP connection of the demo's current session. A row drops
// it at the exact moment the demo is about to write, and that write then
// fails as it does on a dead network, instead of the row waiting for a read
// to time out.
type r2b10Kill struct {
	mu   sync.Mutex
	conn net.Conn
}

func (k *r2b10Kill) set(c net.Conn) {
	k.mu.Lock()
	k.conn = c
	k.mu.Unlock()
}

func (k *r2b10Kill) abort() {
	k.mu.Lock()
	c := k.conn
	k.mu.Unlock()
	if c == nil {
		return
	}
	if tc, ok := c.(*net.TCPConn); ok {
		// A reset, not a FIN: the demo's next write fails at once.
		_ = tc.SetLinger(0)
	}
	_ = c.Close()
}

// r2b10KillListener hands every accepted connection to r2b10Kill.
type r2b10KillListener struct {
	net.Listener
	kill *r2b10Kill
}

func (l *r2b10KillListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.kill.set(c)
	return c, nil
}

// r2b10AgentServerKillable is r2b10AgentServer with the raw connection kept,
// so a row can drop it.
func r2b10AgentServerKillable(t *testing.T, handle func(ctx context.Context, c *websocket.Conn, conn int)) (*httptest.Server, *r2b10Kill) {
	t.Helper()
	kill := &r2b10Kill{}
	srv := httptest.NewUnstartedServer(r2b10AgentHandler(t, handle))
	srv.Listener = &r2b10KillListener{Listener: srv.Listener, kill: kill}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, kill
}

func r2b10Write(t *testing.T, ctx context.Context, c *websocket.Conn, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Errorf("r2b10: marshal: %v", err)
		return
	}
	if err := c.Write(ctx, websocket.MessageText, b); err != nil {
		t.Errorf("r2b10: write %s: %v", b, err)
	}
}

func r2b10Read(t *testing.T, ctx context.Context, c *websocket.Conn) map[string]any {
	t.Helper()
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Errorf("r2b10: read: %v", err)
		return nil
	}
	var f map[string]any
	if err := json.Unmarshal(b, &f); err != nil {
		t.Errorf("r2b10: bad frame %s: %v", b, err)
		return nil
	}
	return f
}

type r2b10Recorder struct {
	mu     sync.Mutex
	frames []map[string]any
}

func (r *r2b10Recorder) add(f map[string]any) {
	if f == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frames = append(r.frames, f)
}

func (r *r2b10Recorder) all() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]map[string]any(nil), r.frames...)
}

func r2b10Op(frames []map[string]any, op string) []map[string]any {
	var out []map[string]any
	for _, f := range frames {
		if f["op"] == op {
			out = append(out, f)
		}
	}
	return out
}

// r2b10Run starts agentCmd and returns its result; callers cancel ctx to stop
// a session that is still draining.
func r2b10Run(t *testing.T, ctx context.Context, out io.Writer, args ...string) <-chan error {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- agentCmd(ctx, append([]string{"demo"}, args...), out) }()
	return ch
}

func r2b10Wait(t *testing.T, ch <-chan error, within time.Duration) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(within):
		t.Fatalf("r2b10: agent demo did not return within %s", within)
		return nil
	}
}

// check.go:78-79: a value with a NUL byte passes envKey and the quote check,
// but os.Setenv refuses it. The key must not be left behind.
func TestR2B10LoadEnvFileRefusesNUL(t *testing.T) {
	// serial: sets environment variables
	os.Unsetenv("GOOD_KEY")
	defer os.Unsetenv("GOOD_KEY")
	path := filepath.Join(t.TempDir(), "r2b10.env")
	if err := os.WriteFile(path, []byte("GOOD_KEY=a\x00b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := loadEnvFile(path)
	if err == nil || !strings.Contains(err.Error(), "--env-file: line 1:") {
		t.Fatalf("loadEnvFile = %v; want an error naming --env-file line 1", err)
	}
	if v, ok := os.LookupEnv("GOOD_KEY"); ok {
		t.Fatalf("GOOD_KEY was set to %q after the refused line", v)
	}
}

// cli.go:145-146: a group with two sub-commands separates the entries with
// exactly one blank line.
func TestR2B10CommandHelpSeparatesEntries(t *testing.T) {
	// serial: changes the package's command table
	defer func(old []command) { commands = old }(commands)
	commands = append(commands, command{
		names:    []string{"agent zz-r2b10"},
		synopsis: "agent zz-r2b10",
		desc:     []string{"a second entry, only for this test"},
	})
	out, ok := commandHelp("agent", nil)
	if !ok {
		t.Fatal("commandHelp(agent) = not ok")
	}
	if !strings.Contains(out, "\n\nusage: dispatch agent zz-r2b10\n") {
		t.Fatalf("the two entries are not separated by one blank line:\n%s", out)
	}
	if strings.Contains(out, "\n\n\nusage:") {
		t.Fatalf("more than one blank line between entries:\n%s", out)
	}
}

// cli.go:179: an unknown command panics, and says which one.
func TestR2B10SynopsisOfPanicsOnUnknown(t *testing.T) {
	t.Parallel()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("synopsisOf(no-such-command) did not panic")
		}
		if got, _ := r.(string); got != "no command no-such-command" {
			t.Fatalf("panic = %v; want %q", r, "no command no-such-command")
		}
	}()
	_ = synopsisOf("no-such-command")
}

// agent.go:42,48: both required values are named in the usage error.
func TestR2B10AgentDemoRequiresURLAndTokens(t *testing.T) {
	// serial: sets environment variables
	t.Setenv("DISPATCH_URL", "")
	t.Setenv("DISPATCH_AGENT_TOKEN", "")
	t.Setenv("DISPATCH_WORKSPACE_TOKEN", "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := agentCmd(ctx, []string{"demo"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "give --url or set DISPATCH_URL") {
		t.Fatalf("no URL: err = %v; want the give --url usage error", err)
	}

	err = agentCmd(ctx, []string{"demo", "--url", "http://127.0.0.1:1"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "set DISPATCH_AGENT_TOKEN and DISPATCH_WORKSPACE_TOKEN") {
		t.Fatalf("no tokens: err = %v; want the token error", err)
	}

	err = agentCmd(ctx, []string{"demo", "--url", "ftp://h"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "must be an http(s) URL") {
		t.Fatalf("bad URL shape: err = %v; want the URL-shape usage error", err)
	}
}

// agent.go:128-132: what agentclient can dial.
func TestR2B10ServerURLShape(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   string
		want bool
	}{
		{"http://h", true},
		{"https://h/", true},
		{"ws://h:1", true},
		{"wss://h", true},
		{"ftp://h", false},
		{"http://u:p@h", false},
		{"http://h/?q=1", false},
		{"http://h/#f", false},
	} {
		if got := serverURLShape(c.in); got != c.want {
			t.Errorf("serverURLShape(%q) = %v; want %v", c.in, got, c.want)
		}
	}
}

// r2b10Out is a writer the test can wait on: it signals on every Write, so a
// row can wait for the exact line it asserts instead of sleeping. A gate also
// runs abort the first time its target appears, in the demo's own goroutine
// and before the demo writes anything else.
type r2b10Out struct {
	mu     sync.Mutex
	b      bytes.Buffer
	ch     chan struct{}
	target string
	abort  func()
	fired  bool
}

func newR2B10Out() *r2b10Out { return &r2b10Out{ch: make(chan struct{}, 1)} }

func newR2B10Gate(target string, abort func()) *r2b10Out {
	o := newR2B10Out()
	o.target, o.abort = target, abort
	return o
}

func (o *r2b10Out) Write(p []byte) (int, error) {
	o.mu.Lock()
	o.b.Write(p)
	hit := o.abort != nil && !o.fired && strings.Contains(o.b.String(), o.target)
	if hit {
		o.fired = true
	}
	o.mu.Unlock()
	if hit {
		o.abort()
	}
	select {
	case o.ch <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (o *r2b10Out) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

func (o *r2b10Out) wait(t *testing.T, substr string, within time.Duration) {
	t.Helper()
	timer := time.NewTimer(within)
	defer timer.Stop()
	for {
		if strings.Contains(o.String(), substr) {
			return
		}
		select {
		case <-o.ch:
		case <-timer.C:
			t.Fatalf("output has no %q within %s:\n%s", substr, within, o.String())
		}
	}
}

// r2b10Ready is the server's first frame; write is the demo's permission to
// reply.
func r2b10Ready(write bool) map[string]any {
	return map[string]any{
		"op": "ready", "agent": map[string]any{"id": "a1", "name": "demo-agent"},
		"workspace": map[string]any{"id": "w1", "name": "Acme"}, "read": true, "write": write,
	}
}

// agent.go:78-79 and 68: a failed dial is not final, so the demo says it will
// reconnect, and the delay doubles between attempts: 1s, then 2s. Cancelling
// while it waits returns nil.
func TestR2B10AgentDemoDialErrorBacksOff(t *testing.T) {
	// serial: sets environment variables
	t.Setenv("DISPATCH_AGENT_TOKEN", "dsp_agent_r2b10")
	t.Setenv("DISPATCH_WORKSPACE_TOKEN", "dsp_ws_r2b10")

	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close() // the port is now refused

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out := newR2B10Out()
	ch := r2b10Run(t, ctx, out, "--url", dead.URL, "--say", "hi")

	out.wait(t, "reconnecting in 1s", 10*time.Second)
	if !strings.Contains(out.String(), "can't reach the server") {
		t.Fatalf("the dial error was not reported:\n%s", out.String())
	}
	// The second refused dial is the one that shows the delay doubling, so this
	// row waits for its line too, about a second after the first.
	out.wait(t, "reconnecting in 2s", 10*time.Second)
	cancel()
	if err := r2b10Wait(t, ch, 10*time.Second); err != nil {
		t.Fatalf("agent demo after cancel = %v; want nil", err)
	}
}

// agent.go:86-87: the connection dies before the --say message goes out, so
// the send fails and ends the session; the demo says it will reconnect, and
// the server receives nothing.
func TestR2B10AgentDemoSaySendFails(t *testing.T) {
	// serial: sets environment variables
	t.Setenv("DISPATCH_AGENT_TOKEN", "dsp_agent_r2b10")
	t.Setenv("DISPATCH_WORKSPACE_TOKEN", "dsp_ws_r2b10")

	var frames atomic.Int32
	srv, kill := r2b10AgentServerKillable(t, func(ctx context.Context, c *websocket.Conn, _ int) {
		r2b10Write(t, ctx, c, r2b10Ready(true))
		if _, _, err := c.Read(ctx); err == nil {
			frames.Add(1)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// The gate drops the connection on the "connected as" line, the last thing
	// the demo writes before the --say send.
	out := newR2B10Gate("connected as", kill.abort)
	ch := r2b10Run(t, ctx, out, "--url", srv.URL, "--say", "hi")

	out.wait(t, "disconnected (failed to write msg", 10*time.Second)
	out.wait(t, "reconnecting in 1s", 10*time.Second)
	cancel()
	if err := r2b10Wait(t, ch, 10*time.Second); err != nil {
		t.Fatalf("agent demo after cancel = %v; want nil", err)
	}
	if n := frames.Load(); n != 0 {
		t.Fatalf("the server read %d frame(s) after the send failed; want none", n)
	}
}

// agent.go:107-109: the connection dies before the reply goes out, so the
// reply's send error ends the session and the message is never acked.
func TestR2B10AgentDemoReplySendFails(t *testing.T) {
	// serial: sets environment variables
	t.Setenv("DISPATCH_AGENT_TOKEN", "dsp_agent_r2b10")
	t.Setenv("DISPATCH_WORKSPACE_TOKEN", "dsp_ws_r2b10")

	var frames atomic.Int32
	srv, kill := r2b10AgentServerKillable(t, func(ctx context.Context, c *websocket.Conn, _ int) {
		r2b10Write(t, ctx, c, r2b10Ready(true))
		r2b10Write(t, ctx, c, map[string]any{
			"op": "msg", "seq": 5,
			"message": map[string]any{"id": "m5", "author": map[string]any{"kind": "user", "id": "u1", "label": "Pat"}, "body": "hello"},
		})
		if _, _, err := c.Read(ctx); err == nil {
			frames.Add(1)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// The gate drops the connection on the "#<seq> ..." line, the last thing
	// the demo writes before it sends the reply.
	out := newR2B10Gate(fmt.Sprintf("#%d user", 5), kill.abort)
	ch := r2b10Run(t, ctx, out, "--url", srv.URL)

	out.wait(t, fmt.Sprintf("#%d user Pat: hello", 5), 10*time.Second)
	out.wait(t, "disconnected (failed to write msg", 10*time.Second)
	out.wait(t, "reconnecting in 1s", 10*time.Second)
	cancel()
	if err := r2b10Wait(t, ch, 10*time.Second); err != nil {
		t.Fatalf("agent demo after cancel = %v; want nil", err)
	}
	if n := frames.Load(); n != 0 {
		t.Fatalf("the server read %d frame(s) after the reply failed; want none", n)
	}
}

// agent.go:111-113: the workspace grants no write, so the demo sends no reply
// and the ack is the write that fails; that error ends the session.
func TestR2B10AgentDemoAckSendFails(t *testing.T) {
	// serial: sets environment variables
	t.Setenv("DISPATCH_AGENT_TOKEN", "dsp_agent_r2b10")
	t.Setenv("DISPATCH_WORKSPACE_TOKEN", "dsp_ws_r2b10")

	var frames atomic.Int32
	srv, kill := r2b10AgentServerKillable(t, func(ctx context.Context, c *websocket.Conn, _ int) {
		r2b10Write(t, ctx, c, r2b10Ready(false))
		r2b10Write(t, ctx, c, map[string]any{
			"op": "msg", "seq": 6,
			"message": map[string]any{"id": "m6", "author": map[string]any{"kind": "user", "id": "u1", "label": "Pat"}, "body": "hello"},
		})
		if _, _, err := c.Read(ctx); err == nil {
			frames.Add(1)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// Same gate: the demo writes the "#<seq> ..." line, then tries the ack.
	out := newR2B10Gate(fmt.Sprintf("#%d user", 6), kill.abort)
	ch := r2b10Run(t, ctx, out, "--url", srv.URL)

	out.wait(t, fmt.Sprintf("#%d user Pat: hello", 6), 10*time.Second)
	out.wait(t, "disconnected (failed to write msg", 10*time.Second)
	out.wait(t, "reconnecting in 1s", 10*time.Second)
	cancel()
	if err := r2b10Wait(t, ch, 10*time.Second); err != nil {
		t.Fatalf("agent demo after cancel = %v; want nil", err)
	}
	if n := frames.Load(); n != 0 {
		t.Fatalf("the server read %d frame(s) after the ack failed; want none", n)
	}
}

// agent.go:101-102 and 115: a threaded message prints where it is, and an
// error frame is printed as error <id>: <rule> <detail>.
func TestR2B10AgentDemoThreadedMessageAndError(t *testing.T) {
	// serial: sets environment variables
	t.Setenv("DISPATCH_AGENT_TOKEN", "dsp_agent_r2b10")
	t.Setenv("DISPATCH_WORKSPACE_TOKEN", "dsp_ws_r2b10")

	srv := r2b10AgentServer(t, func(ctx context.Context, c *websocket.Conn, _ int) {
		r2b10Write(t, ctx, c, map[string]any{
			"op": "ready", "agent": map[string]any{"id": "a1", "name": "demo-agent"},
			"workspace": map[string]any{"id": "w1", "name": "Acme"}, "read": true, "write": true,
		})
		r2b10Write(t, ctx, c, map[string]any{
			"op": "msg", "seq": 3,
			"message": map[string]any{
				"id": "m3", "thread_id": "t1",
				"author": map[string]any{"kind": "user", "id": "u1", "label": "Pat"}, "body": "in a thread",
			},
		})
		// The threaded message is acked, and never replied to.
		for {
			f := r2b10Read(t, ctx, c)
			if f == nil {
				return
			}
			if f["op"] == "ack" {
				break
			}
		}
		r2b10Write(t, ctx, c, map[string]any{"op": "error", "id": "E1", "error": "rate", "detail": "slow down"})
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out := newR2B10Out()
	ch := r2b10Run(t, ctx, out, "--url", srv.URL)

	out.wait(t, "error E1: rate slow down", 10*time.Second)
	cancel()
	if err := r2b10Wait(t, ch, 10*time.Second); err != nil {
		t.Fatalf("agent demo after cancel = %v; want nil", err)
	}
	if !strings.Contains(out.String(), fmt.Sprintf("#%d user Pat: in a thread (in thread t1)", 3)) {
		t.Fatalf("output has no threaded message line:\n%s", out.String())
	}
}

// agent.go:50-115: one full session. The fake server receives the --say
// message, then sends a msg frame; the demo replies in the thread and acks
// it, and prints the #<seq> line.
func TestR2B10AgentDemoSession(t *testing.T) {
	// serial: sets environment variables
	t.Setenv("DISPATCH_AGENT_TOKEN", "dsp_agent_r2b10")
	t.Setenv("DISPATCH_WORKSPACE_TOKEN", "dsp_ws_r2b10")

	var rec r2b10Recorder
	acked := make(chan struct{})
	var once sync.Once
	srv := r2b10AgentServer(t, func(ctx context.Context, c *websocket.Conn, _ int) {
		r2b10Write(t, ctx, c, map[string]any{
			"op": "ready", "agent": map[string]any{"id": "a1", "name": "demo-agent"},
			"workspace": map[string]any{"id": "w1", "name": "Acme"}, "read": true, "write": true,
		})
		// The --say message goes out before the first frame is read.
		rec.add(r2b10Read(t, ctx, c))
		r2b10Write(t, ctx, c, map[string]any{
			"op": "msg", "seq": 7,
			"message": map[string]any{"id": "m1", "author": map[string]any{"kind": "user", "id": "u1", "label": "Pat"}, "body": "hello"},
		})
		for {
			f := r2b10Read(t, ctx, c)
			if f == nil {
				return
			}
			rec.add(f)
			if f["op"] == "ack" {
				once.Do(func() { close(acked) })
				return
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out bytes.Buffer
	ch := r2b10Run(t, ctx, &out, "--url", srv.URL, "--say", "hi")

	select {
	case <-acked:
	case <-ctx.Done():
		t.Fatalf("the fake server saw no ack within the deadline; output:\n%s", out.String())
	}
	cancel()
	if err := r2b10Wait(t, ch, 10*time.Second); err != nil {
		t.Fatalf("agent demo after cancel = %v; want nil", err)
	}

	frames := rec.all()
	sends := r2b10Op(frames, "send")
	if len(sends) != 2 {
		t.Fatalf("send frames = %d; want 2 (say, reply)\n%v", len(sends), frames)
	}
	if sends[0]["id"] != "say" || sends[0]["body"] != "hi" || sends[0]["thread_id"] != "" {
		t.Fatalf("say frame = %v; want id say, body hi, no thread", sends[0])
	}
	if sends[1]["id"] != "r1" || sends[1]["thread_id"] != "m1" || !strings.Contains(sends[1]["body"].(string), `got it: "hello"`) {
		t.Fatalf("reply frame = %v; want r1 in thread m1 with the body quoted", sends[1])
	}
	acks := r2b10Op(frames, "ack")
	if len(acks) != 1 || acks[0]["seq"] != float64(7) {
		t.Fatalf("ack frames = %v; want one ack for seq 7", acks)
	}
	if !strings.Contains(out.String(), fmt.Sprintf("#%d user Pat: hello", 7)) {
		t.Fatalf("output has no first message line:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "connected as demo-agent in Acme") {
		t.Fatalf("output has no connected line:\n%s", out.String())
	}
}

// agent.go:63-64: a final close ends the command instead of reconnecting.
func TestR2B10AgentDemoFinalClose(t *testing.T) {
	// serial: sets environment variables
	t.Setenv("DISPATCH_AGENT_TOKEN", "dsp_agent_r2b10")
	t.Setenv("DISPATCH_WORKSPACE_TOKEN", "dsp_ws_r2b10")

	srv := r2b10AgentServer(t, func(ctx context.Context, c *websocket.Conn, _ int) {
		r2b10Write(t, ctx, c, map[string]any{
			"op": "ready", "agent": map[string]any{"id": "a1", "name": "demo-agent"},
			"workspace": map[string]any{"id": "w1", "name": "Acme"}, "read": true, "write": true,
		})
		if err := c.Close(websocket.StatusCode(4401), "revoked"); err != nil {
			t.Errorf("r2b10: close: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out bytes.Buffer
	err := r2b10Wait(t, r2b10Run(t, ctx, &out, "--url", srv.URL), 15*time.Second)
	if err == nil || !strings.Contains(err.Error(), "disconnected for good") {
		t.Fatalf("final close: err = %v; want disconnected for good", err)
	}
	if strings.Contains(out.String(), "reconnecting in") {
		t.Fatalf("a final close printed a reconnect:\n%s", out.String())
	}
}

// agent.go:65-71: a non-final close reconnects after 1s, and the next session
// prints its message and acks it.
func TestR2B10AgentDemoReconnects(t *testing.T) {
	// serial: sets environment variables
	t.Setenv("DISPATCH_AGENT_TOKEN", "dsp_agent_r2b10")
	t.Setenv("DISPATCH_WORKSPACE_TOKEN", "dsp_ws_r2b10")

	acked := make(chan struct{})
	var once sync.Once
	srv := r2b10AgentServer(t, func(ctx context.Context, c *websocket.Conn, conn int) {
		r2b10Write(t, ctx, c, map[string]any{
			"op": "ready", "agent": map[string]any{"id": "a1", "name": "demo-agent"},
			"workspace": map[string]any{"id": "w1", "name": "Acme"}, "read": true, "write": true,
		})
		if conn == 1 {
			if err := c.Close(websocket.StatusGoingAway, "restart"); err != nil {
				t.Errorf("r2b10: close: %v", err)
			}
			return
		}
		r2b10Write(t, ctx, c, map[string]any{
			"op": "msg", "seq": 9,
			"message": map[string]any{"id": "m2", "author": map[string]any{"kind": "user", "id": "u1", "label": "Pat"}, "body": "again"},
		})
		for {
			f := r2b10Read(t, ctx, c)
			if f == nil {
				return
			}
			if f["op"] == "ack" {
				once.Do(func() { close(acked) })
				return
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer
	ch := r2b10Run(t, ctx, &out, "--url", srv.URL)

	select {
	case <-acked:
	case <-ctx.Done():
		t.Fatalf("the reconnect never produced an ack; output:\n%s", out.String())
	}
	cancel()
	if err := r2b10Wait(t, ch, 10*time.Second); err != nil {
		t.Fatalf("agent demo after cancel = %v; want nil", err)
	}
	if !strings.Contains(out.String(), "reconnecting in 1s") {
		t.Fatalf("output has no reconnect line:\n%s", out.String())
	}
	if !strings.Contains(out.String(), fmt.Sprintf("#%d user Pat: again", 9)) {
		t.Fatalf("output has no reconnected message line:\n%s", out.String())
	}
}
