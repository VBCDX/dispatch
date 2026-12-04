package vbcdx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// R2's remaining statements in this package: three refusals on the way to a
// control-plane answer (a certificate that is not one, a client certificate
// with no client-auth use, and a request or reply that cannot be built or
// read), the error that is not a path error, and the refusal type's own
// string and predicate. Each row names the statements it covers.

// A chain of two PEM blocks whose first is not a certificate fails at the
// parse, not at the count.
func TestR2B11ParseChainRefusesACertificateItCannotParse(t *testing.T) {
	p := newPKI(t, "control")
	notACert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("r2b11 not a certificate")})
	chain := append(notACert, p.pemC...)

	_, _, err := ParseChain(chain, ServiceURI)
	// link.go:79-82: the first block is reported as the certificate.
	if err == nil || !strings.Contains(err.Error(), "certificate:") {
		t.Fatalf("link.go:79-82: ParseChain = %v; want the parse refusal", err)
	}
}

// A client certificate with no key-usage extension passes the standard
// client-auth verification (an absent extension means any use), so only the
// listener's own callback can refuse it: the proof that the callback is what
// keeps a certificate without client-auth out.
func TestR2B11ServerTLSRefusesACertificateWithNoClientAuthUse(t *testing.T) {
	p := newPKI(t, "control")
	id := p.service()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	serverErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		tc := tls.Server(conn, id.ServerTLS())
		serverErr <- tc.Handshake()
		tc.Close()
	}()

	roots := x509.NewCertPool()
	roots.AddCert(p.ca)
	// The client's own error is the alert it gets back; the server's is the
	// one this row reads.
	conn, _ := tls.Dial("tcp", ln.Addr().String(), &tls.Config{
		RootCAs:      roots,
		Certificates: []tls.Certificate{p.client([]string{ControlURI})},
		MinVersion:   tls.VersionTLS13,
	})
	if conn != nil {
		conn.Close()
	}
	select {
	case err := <-serverErr:
		// link.go:122-127: the certificate names control but is not for
		// client auth.
		if err == nil || !strings.Contains(err.Error(), "not for client auth") {
			t.Fatalf("link.go:122-127: the handshake = %v; want the client-auth refusal", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("link.go:122-127: the handshake never finished")
	}
}

// r2b11ReadError is what a reply body that cannot be read returns.
var r2b11ReadError = errors.New("r2b11 the reply body could not be read")

type r2b11Body struct{}

func (r2b11Body) Read([]byte) (int, error) { return 0, r2b11ReadError }
func (r2b11Body) Close() error             { return nil }

// r2b11Transport answers every request with a 200 whose body fails on read.
type r2b11Transport struct{}

func (r2b11Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: r2b11Body{}, Request: req}, nil
}

// A control URL that cannot become a request, and a reply that cannot be
// read, are both reported as themselves rather than read as an answer.
func TestR2B11TheKeysClientReportsAFailureBeforeAnAnswer(t *testing.T) {
	t.Run("link.go:174-177 the control URL cannot be a request", func(t *testing.T) {
		k := &KeysClient{url: "https://bad host/control/v1/keys", client: http.DefaultClient}
		if _, err := k.Fetch(context.Background()); err == nil {
			t.Fatal("link.go:174-177: a URL with a space in its host was accepted")
		}
	})
	t.Run("link.go:183-186 the reply body cannot be read", func(t *testing.T) {
		k := &KeysClient{url: "https://control.invalid/control/v1/keys", client: &http.Client{Transport: r2b11Transport{}}}
		if _, err := k.Fetch(context.Background()); !errors.Is(err, r2b11ReadError) {
			t.Fatalf("link.go:183-186: Fetch = %v; want the read failure", err)
		}
	})
}

// The same two failures on the offer client.
func TestR2B11ThePointerClientReportsAFailureBeforeAnAnswer(t *testing.T) {
	t.Run("pointers.go:74-77 the control URL cannot be a request", func(t *testing.T) {
		c := &PointerClient{url: "https://bad host/control/v1/pointers", client: http.DefaultClient}
		if _, err := c.Offer(context.Background(), PointerOffer{}); err == nil {
			t.Fatal("pointers.go:74-77: a URL with a space in its host was accepted")
		}
	})
	t.Run("pointers.go:86-89 the reply body cannot be read", func(t *testing.T) {
		c := &PointerClient{url: "https://control.invalid/control/v1/pointers", client: &http.Client{Transport: r2b11Transport{}}}
		if _, err := c.Offer(context.Background(), PointerOffer{}); !errors.Is(err, r2b11ReadError) {
			t.Fatalf("pointers.go:86-89: Offer = %v; want the read failure", err)
		}
	})
}

// An error that is not a *fs.PathError is returned as it is.
func TestR2B11PathlessKeepsAnErrorThatIsNotAPathError(t *testing.T) {
	sentinel := errors.New("r2b11 not a path error")
	if got := pathless(sentinel); !errors.Is(got, sentinel) {
		t.Fatalf("link.go:219-223: pathless = %v; want the error unchanged", got)
	}
}

// A refusal says what it is, and IsRefused tells a refusal from any other
// error.
func TestR2B11RefusalsReadAndAreRecognised(t *testing.T) {
	// verifier.go:86: the string an operator sees.
	if got, want := Signature.Error(), "assertion refused: signature"; got != want {
		t.Errorf("verifier.go:86: Refused.Error() = %q; want %q", got, want)
	}
	// verifier.go:369-373: a refusal, and something that is not one.
	if !IsRefused(Signature) {
		t.Error("verifier.go:371-372: IsRefused(Signature) = false")
	}
	if IsRefused(errors.New("r2b11 not a refusal")) {
		t.Error("verifier.go:371-372: IsRefused(non-refusal) = true")
	}
}

// A signature that is not base64url is malformed, refused before any key
// lookup: the header and payload are well formed in this row.
func TestR2B11ASignatureThatIsNotBase64IsMalformed(t *testing.T) {
	const now = 1_800_000_000
	s := newSigner(t, "k1")
	parts := strings.Split(s.assertion(now, "j-r2b11", nil), ".")
	parts[2] = "not base64url!"
	_, err := NewVerifier("dispatch", s.jwks(), now).Verify(context.Background(),
		strings.Join(parts, "."), now, noRefresh(t))
	// verifier.go:276-279: the decode failure is Malformed.
	if !errors.Is(err, Malformed) {
		t.Fatalf("verifier.go:276-279: Verify = %v; want %v", err, Malformed)
	}
}
