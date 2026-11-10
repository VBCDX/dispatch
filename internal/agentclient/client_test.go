package agentclient

import (
	"context"
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"
)

const canary = "Zq9.SECRET-canary"

func TestWSURL(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"http://h:8080", "ws://h:8080/agent/v1/ws"},
		{"https://h/", "wss://h/agent/v1/ws"},
		{"ws://h", "ws://h/agent/v1/ws"},
		{"wss://h", "wss://h/agent/v1/ws"},
	} {
		if got, err := WSURL(c.in); err != nil || got != c.want {
			t.Errorf("WSURL(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	// A refused URL is never repeated: not a parse error's url.Error, not a
	// wrong scheme.
	for _, in := range []string{"http://[::1/" + canary, "ftp://u:" + canary + "@h", "%zz" + canary, canary} {
		_, err := WSURL(in)
		if err == nil {
			t.Errorf("WSURL(%q) accepted", in)
			continue
		}
		if strings.Contains(err.Error(), canary) {
			t.Errorf("WSURL(%q) repeated the value: %v", in, err)
		}
	}
}

// A failed dial names the cause, not the URL: its query or user name can be
// a token.
func TestDialErrorHasNoURL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, server := range []string{
		"http://127.0.0.1:1/?t=" + canary,
		"http://" + canary + "@127.0.0.1:1",
		"http://u:" + canary + "@127.0.0.1:1",
		"http://127.0.0.1:1/" + canary,
	} {
		_, err := Dial(ctx, server, "agent-token", "workspace-token")
		if err == nil {
			t.Fatalf("Dial(%q) connected to port 1", server)
		}
		if strings.Contains(err.Error(), canary) {
			t.Errorf("Dial(%q) error repeats the URL: %v", server, err)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Errorf("Dial(%q) = %v; want the refused connection kept in the chain", server, err)
		}
	}
}
