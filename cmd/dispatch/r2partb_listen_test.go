package main

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

// r2partbAddr is the address a fake listener reports.
type r2partbAddr struct{}

func (r2partbAddr) Network() string { return "tcp" }
func (r2partbAddr) String() string  { return "r2partb-listener" }

// r2partbListener accepts nothing: every Accept returns err.
type r2partbListener struct{ err error }

func (l r2partbListener) Accept() (net.Conn, error) { return nil, l.err }
func (r2partbListener) Close() error                { return nil }
func (r2partbListener) Addr() net.Addr              { return r2partbAddr{} }

var errR2PartBAccept = errors.New("r2partb: the listener refuses every connection")

// serve returns the error its HTTP server stopped with. A real listener does
// not reach that line in a test: it either serves until the context ends or
// the address is refused at net.Listen, so the row swaps listen for one whose
// Accept fails and the server stops at once.
// serial: sets environment variables and swaps the package's listen.
func TestR2PartBServeReturnsTheServeError(t *testing.T) {
	clearAuthEnv(t)
	addr := freeAddr(t)
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("LISTEN_ADDR", addr)
	t.Setenv("PUBLIC_URL", "http://"+addr)

	old := listen
	listen = func(network, address string) (net.Listener, error) {
		if network != "tcp" || address != addr {
			t.Errorf("listen(%q, %q), want (%q, %q)", network, address, "tcp", addr)
		}
		return r2partbListener{err: errR2PartBAccept}, nil
	}
	t.Cleanup(func() { listen = old })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := serve(ctx)
	if !errors.Is(err, errR2PartBAccept) {
		t.Fatalf("serve returned %v, want the Serve error %v", err, errR2PartBAccept)
	}
}
