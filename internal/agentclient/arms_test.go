package agentclient

// These tests drive the error and close arms of client.go that the server
// integration tests (internal/server/agent_test.go) never reach: a refused
// handshake, a dial that fails before the ready frame, a bad frame, and the
// redaction of a value a hostile server can echo back. Each arm is a row in
// docs/coverage-arms.tsv, and the PR body names the product change that
// reddens each test.
//
// The fake servers here are the real wire: an httptest server that upgrades
// with github.com/coder/websocket's own Accept, or a hand-written 101 when a
// test must break one header the library's server always sets correctly.
// Nothing below reaches into the client's state: every arm but the JSON-encoder
// guard (which no exported method can hand a value it cannot encode) is driven
// through Dial, Next, Close or Send on a socket a server really accepted.

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// upgradeServer starts a server that upgrades every request and hands the
// socket to fn. fn must return when the client closes it, which every test
// below guarantees, so the server's Close in cleanup cannot wait on a handler.
func upgradeServer(t *testing.T, fn func(ctx context.Context, c *websocket.Conn)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		fn(ctx, c)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// rawHandshake starts a server that answers the upgrade itself and writes the
// headers headers returns. The accept header is computed from the client's
// key, so a test can pass every check before the one it means to break.
func rawHandshake(t *testing.T, headers func(u string) []string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("the test server cannot hijack the connection")
			return
		}
		conn, brw, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		u := "ws://" + r.Host + r.URL.RequestURI()
		_, _ = fmt.Fprint(brw, "HTTP/1.1 101 Switching Protocols\r\n")
		_, _ = fmt.Fprintf(brw, "Sec-WebSocket-Accept: %s\r\n", acceptKey(r.Header.Get("Sec-WebSocket-Key")))
		for _, h := range headers(u) {
			_, _ = fmt.Fprintf(brw, "%s\r\n", h)
		}
		_, _ = fmt.Fprint(brw, "\r\n")
		_ = brw.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// acceptKey is the Sec-WebSocket-Accept a correct 101 carries for key.
func acceptKey(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// A refused handshake keeps the status and the server's reason, and says them
// in one line: the agent shows this text to a person, and a bare "401" leaves
// them with nothing to act on.
func TestDialReportsARefusedHandshake(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied: the agent token was revoked", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, srv.URL, "agent-token", "workspace-token")
	if c != nil {
		t.Fatalf("Dial returned a client for a refused handshake")
	}
	var he *HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("Dial = %v; want the refusal as *HTTPError", err)
	}
	if he.Status != http.StatusUnauthorized || he.Body != "denied: the agent token was revoked" {
		t.Fatalf("HTTPError = %d %q; want 401 and the body the server sent", he.Status, he.Body)
	}
	if got, want := err.Error(), "dispatch: 401 denied: the agent token was revoked"; got != want {
		t.Fatalf("Error() = %q; want %q", got, want)
	}
}

// A server URL that is not http(s) is refused before a socket is opened, and
// the refusal names the rule rather than repeating the value.
func TestDialRefusesAServerURLThatIsNotHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, "ftp://"+canary+"@127.0.0.1:1", "agent-token", "workspace-token")
	if c != nil {
		t.Fatalf("Dial returned a client for an ftp URL")
	}
	if err == nil {
		t.Fatal("Dial accepted an ftp URL")
	}
	if got, want := err.Error(), "dispatch: server URL must be http or https"; got != want {
		t.Fatalf("Dial = %q; want %q", got, want)
	}
	if strings.Contains(err.Error(), canary) {
		t.Fatalf("Dial repeated the value: %v", err)
	}
}

// A socket that closes before the ready frame fails the dial and leaves no
// client behind: a caller that got a client here would send into a dead socket.
func TestDialFailsWhenTheFirstFrameIsNotAFrame(t *testing.T) {
	srv := upgradeServer(t, func(ctx context.Context, c *websocket.Conn) {
		_ = c.Write(ctx, websocket.MessageText, []byte("{"))
		_, _, _ = c.Read(ctx)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, srv.URL, "agent-token", "workspace-token")
	if c != nil {
		t.Fatalf("Dial returned a client after an unreadable first frame")
	}
	if err == nil || !strings.Contains(err.Error(), "dispatch: bad frame") {
		t.Fatalf("Dial = %v; want the unreadable frame reported", err)
	}
}

// The first frame must be the server's ready frame: anything else is a
// protocol mismatch, not a connection to send on.
func TestDialFailsWhenTheFirstFrameIsNotReady(t *testing.T) {
	srv := upgradeServer(t, func(ctx context.Context, c *websocket.Conn) {
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"op":"message","id":"msg_1"}`))
		_, _, _ = c.Read(ctx)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, srv.URL, "agent-token", "workspace-token")
	if c != nil {
		t.Fatalf("Dial returned a client for a first frame that was not ready")
	}
	if want := `dispatch: expected a ready frame, got "message"`; err == nil || err.Error() != want {
		t.Fatalf("Dial = %v; want %q", err, want)
	}
}

// A frame that is not JSON is a broken server, and the error says so instead
// of handing back an empty frame a caller would act on.
func TestNextReportsAFrameThatIsNotJSON(t *testing.T) {
	srv := upgradeServer(t, func(ctx context.Context, c *websocket.Conn) {
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"op":"ready"}`))
		_ = c.Write(ctx, websocket.MessageText, []byte("{"))
		_, _, _ = c.Read(ctx)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, srv.URL, "agent-token", "workspace-token")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.CloseNow()

	f, err := c.Next(ctx)
	if err == nil || !strings.Contains(err.Error(), "dispatch: bad frame") {
		t.Fatalf("Next = %+v, %v; want the unreadable frame reported", f, err)
	}
	if f.Op != "" {
		t.Fatalf("Next returned %+v with the error; want the zero frame", f)
	}
}

// write marshals before it writes, so a value the encoder refuses never
// reaches the socket. Send and Ack both pass maps and cannot hit this, so the
// guard is called directly: it is the package's own contract, and a caller
// inside the package can hand it any value.
func TestWriteReportsAnUnencodableFrame(t *testing.T) {
	var c Client
	err := c.write(context.Background(), make(chan int))
	var ute *json.UnsupportedTypeError
	if !errors.As(err, &ute) {
		t.Fatalf("write = %v; want *json.UnsupportedTypeError", err)
	}
}

// Close is a normal closure, not a dropped socket: an agent that closes gets
// the server's 1000, so a reconnect loop can tell a clean exit from a crash.
func TestCloseClosesNormally(t *testing.T) {
	seen := make(chan websocket.StatusCode, 1)
	srv := upgradeServer(t, func(ctx context.Context, c *websocket.Conn) {
		if err := c.Write(ctx, websocket.MessageText, []byte(`{"op":"ready"}`)); err != nil {
			return
		}
		_, _, err := c.Read(ctx)
		seen <- websocket.CloseStatus(err)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, srv.URL, "agent-token", "workspace-token")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case code := <-seen:
		if code != websocket.StatusNormalClosure {
			t.Fatalf("the server saw close code %v; want %d", code, websocket.StatusNormalClosure)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not see the close frame")
	}
}

// A server controls the text of its own protocol errors, so it can echo the
// URL it was dialled at into one. The redaction has to hold for that error
// too: the URL's query can be a token.
func TestDialRedactsAURLTheServerEchoesBack(t *testing.T) {
	srv := rawHandshake(t, func(u string) []string {
		return []string{
			"Connection: Upgrade",
			"Upgrade: websocket",
			// A protocol violation that quotes the URL back at the client.
			"Sec-WebSocket-Protocol: " + u,
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := Dial(ctx, srv.URL+"?t="+canary, "agent-token", "workspace-token")
	if err == nil {
		t.Fatal("Dial accepted a handshake whose subprotocol violated the protocol")
	}
	if strings.Contains(err.Error(), canary) {
		t.Fatalf("Dial repeated the URL: %v", err)
	}
	if got, want := err.Error(), "dispatch: can't reach the server"; got != want {
		t.Fatalf("Dial = %q; want %q", got, want)
	}
}

// An error whose text holds no URL is kept as it is, cause and all: rewriting
// it would hide which side of the handshake failed.
func TestDialKeepsAnErrorThatCarriesNoURL(t *testing.T) {
	srv := rawHandshake(t, func(string) []string {
		return []string{
			// The library refuses this before the accept check, and its text
			// names the header, not the URL.
			"Connection: keep-alive",
			"Upgrade: websocket",
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := Dial(ctx, srv.URL+"?t="+canary, "agent-token", "workspace-token")
	if err == nil {
		t.Fatal("Dial accepted a handshake whose Connection header did not ask to upgrade")
	}
	if !strings.Contains(err.Error(), `Connection header "keep-alive" does not contain Upgrade`) {
		t.Fatalf("Dial = %v; want the library's protocol error kept", err)
	}
	if strings.Contains(err.Error(), canary) {
		t.Fatalf("Dial repeated the URL: %v", err)
	}
	var he *HTTPError
	if errors.As(err, &he) {
		t.Fatalf("Dial = %v; want a protocol error, not a refused handshake", err)
	}
}
