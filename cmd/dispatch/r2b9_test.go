package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/auth/oidctest"
	"github.com/VBCDX/dispatch/internal/config"
	"github.com/VBCDX/dispatch/internal/store"
	"github.com/VBCDX/dispatch/internal/vbcdx"
)

// r2b9Env blanks every variable the settings read, so a value inherited from
// the environment running the tests cannot change what a row proves.
// serial: sets environment variables
func r2b9Env(t *testing.T) {
	t.Helper()
	clearAuthEnv(t)
	for _, k := range []string{
		"LOG_LEVEL", "VBCDX_LINK_ADDR", "VBCDX_SERVICE_CERT", "VBCDX_SERVICE_KEY", "VBCDX_CONTROL_URL",
	} {
		t.Setenv(k, "")
	}
}

// r2b9Local points DATA_DIR, LISTEN_ADDR and PUBLIC_URL at a fresh directory
// and a free loopback port, and returns both. A row that is meant to start
// serve uses r2b9LocalHeld instead: freeAddr closes its listener, so the port
// can be taken before serve binds it.
// serial: sets environment variables
func r2b9Local(t *testing.T) (addr, dataDir string) {
	t.Helper()
	dataDir = t.TempDir()
	addr = freeAddr(t)
	t.Setenv("DATA_DIR", dataDir)
	t.Setenv("LISTEN_ADDR", addr)
	t.Setenv("PUBLIC_URL", "http://"+addr)
	return addr, dataDir
}

// r2b9LocalHeld is r2b9Local for a row that starts serve: the main listener is
// bound here and serve adopts it through the listen seam, so no neighbour can
// take the port between the choice and the bind. The listener is the one the
// row must read when it proves a shutdown; serve is the only thing that closes
// it before the row's cleanup.
// serial: sets environment variables and swaps the package's listen.
func r2b9LocalHeld(t *testing.T) (addr, dataDir string, held *heldListen) {
	t.Helper()
	dataDir = t.TempDir()
	addr, held = holdListen(t)
	t.Setenv("DATA_DIR", dataDir)
	t.Setenv("LISTEN_ADDR", addr)
	t.Setenv("PUBLIC_URL", "http://"+addr)
	return addr, dataDir, held
}

// r2b9Srv is one serve() call running in the background.
type r2b9Srv struct {
	t      *testing.T
	done   chan error
	cancel context.CancelFunc
	// client is the row's own, so stop can drop its idle connections: a
	// dialed-but-unused one makes http.Server.Shutdown wait five seconds.
	client *http.Client
	// addr and linkAddr are the addresses this start was given: the row reads
	// them instead of the values it set itself.
	addr     string
	linkAddr string
}

// r2b9Spawn starts one serve call with the environment as it stands.
func r2b9Spawn(t *testing.T) *r2b9Srv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &r2b9Srv{
		t:      t,
		done:   make(chan error, 1),
		cancel: cancel,
		// The timeout bounds every /readyz poll: a listener that took this
		// port and accepts without answering would otherwise block the poll,
		// and the poll could never see serve's bind error.
		client:   &http.Client{Timeout: 2 * time.Second},
		addr:     os.Getenv("LISTEN_ADDR"),
		linkAddr: os.Getenv("VBCDX_LINK_ADDR"),
	}
	go func() { s.done <- serve(ctx) }()
	t.Cleanup(cancel)
	return s
}

// r2b9Start starts serve with the environment as it stands and returns it once
// its main listener answers /readyz, and in control-plane mode once its link
// listener accepts a connection too. Rows that call it hold every address
// serve binds (r2b9LocalHeld for the main listener, holdListen for the link),
// so the port is never free and there is nothing to re-pick: a start that
// exits with an error fails the row with that error, which is the failure the
// row is there to see. Retrying with new ports would bind a listener the row
// does not hold and make an assertion read a server that never ran.
func r2b9Start(t *testing.T) *r2b9Srv {
	t.Helper()
	s := r2b9Spawn(t)
	if err := s.waitReady(); err != nil {
		t.Fatalf("serve did not start: %v", err)
	}
	if s.linkAddr != "" {
		if err := s.waitListening(); err != nil {
			t.Fatalf("serve did not start the link listener: %v", err)
		}
	}
	return s
}

// waitReady answers when /readyz on the main listener is 200. A start that has
// exited is an error, so a port that was taken can be told from a slow server.
func (s *r2b9Srv) waitReady() error {
	base := "http://" + s.addr
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-s.done:
			if err == nil {
				return errors.New("serve exited before it was ready")
			}
			return fmt.Errorf("serve exited before it was ready: %w", err)
		default:
		}
		res, err := s.client.Get(base + "/readyz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("%s/readyz never answered 200", base)
}

// waitListening answers when the link address accepts a TCP connection: /readyz
// alone is not enough, because serve binds the main listener first and the link
// listener after the key fetch.
func (s *r2b9Srv) waitListening() error {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-s.done:
			if err == nil {
				return errors.New("serve exited before the link listener was up")
			}
			return fmt.Errorf("serve exited before the link listener was up: %w", err)
		default:
		}
		if c, err := net.DialTimeout("tcp", s.linkAddr, 200*time.Millisecond); err == nil {
			c.Close()
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("%s never accepted a connection", s.linkAddr)
}

// stop cancels the context and returns serve's result.
func (s *r2b9Srv) stop() error {
	s.t.Helper()
	s.client.CloseIdleConnections()
	s.cancel()
	select {
	case err := <-s.done:
		return err
	case <-time.After(30 * time.Second):
		s.t.Fatal("serve did not shut down")
		return nil
	}
}

// r2b9NothingListens reports whether addr refuses a connection, i.e. a failed
// start left nothing behind on it.
func r2b9NothingListens(t *testing.T, addr string) bool {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		c.Close()
		return false
	}
	return true
}

// r2b9CaptureStderr swaps os.Stderr for a pipe: serve's logger writes there,
// so a row can prove which warning a start logged. The returned function
// restores it and returns what was written.
func r2b9CaptureStderr(t *testing.T) func() string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() { io.Copy(&buf, r); close(done) }()
	var once sync.Once
	stop := func() string {
		once.Do(func() {
			w.Close()
			<-done
			os.Stderr = old
			r.Close()
		})
		return buf.String()
	}
	t.Cleanup(func() { stop() })
	return stop
}

// r2b9Log captures stderr while serve runs, and can be read before the pipe is
// closed: a row that must prove an ordering waits for the line instead of
// assuming it is there.
type r2b9Log struct {
	t    *testing.T
	mu   sync.Mutex
	buf  bytes.Buffer
	r    *os.File
	w    *os.File
	old  *os.File
	done chan struct{}
	once sync.Once
}

// captureLog starts capturing stderr, and restores it when the test ends.
func r2b9CaptureLog(t *testing.T) *r2b9Log {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	l := &r2b9Log{t: t, r: r, w: w, old: old, done: make(chan struct{})}
	go func() {
		defer close(l.done)
		p := make([]byte, 4096)
		for {
			n, err := r.Read(p)
			if n > 0 {
				l.mu.Lock()
				l.buf.Write(p[:n])
				l.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { l.stop() })
	return l
}

// String is what has been written so far.
func (l *r2b9Log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// waitFor waits until the log contains sub, and fails if serve exits first: the
// line is the proof that what it says happened has happened.
func (l *r2b9Log) waitFor(s *r2b9Srv, sub string) {
	l.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(l.String(), sub) {
			return
		}
		select {
		case err := <-s.done:
			l.t.Fatalf("serve exited before the log said %q: %v", sub, err)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	l.t.Fatalf("the log never said %q: %q", sub, l.String())
}

// stop closes the pipe, restores stderr and returns everything written.
func (l *r2b9Log) stop() string {
	l.once.Do(func() {
		l.w.Close()
		<-l.done
		os.Stderr = l.old
		l.r.Close()
	})
	return l.String()
}

// r2b9ServeRefused calls serve with a deadline and returns its error. A start
// that does not refuse within 20 s fails the row with its own message instead
// of hanging the package until go test's timeout, and the cleanup cancels the
// context so nothing serve started outlives the row.
func r2b9ServeRefused(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	err := serve(ctx)
	if err == nil && ctx.Err() != nil {
		t.Fatalf("serve ran until the 20 s deadline instead of refusing")
	}
	return err
}

// r2b9Opened reports whether the store file serve would use exists.
func r2b9Opened(t *testing.T, dataDir string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(dataDir, "dispatch.db"))
	return err == nil
}

// newLogger's level is whatever LOG_LEVEL says, and an unreadable value falls
// back to Info instead of failing the start.
func TestR2B9NewLoggerFallsBackToInfo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newLogger("loud")
	if l.Enabled(ctx, slog.LevelDebug) {
		t.Error("an unreadable LOG_LEVEL enabled debug: the fallback is not Info")
	}
	if !l.Enabled(ctx, slog.LevelInfo) {
		t.Error("an unreadable LOG_LEVEL disabled Info: the fallback is not Info")
	}
	if !newLogger("debug").Enabled(ctx, slog.LevelDebug) {
		t.Error(`LOG_LEVEL "debug" did not enable debug`)
	}
}

// TestR2B9ServeStartupErrors is the start-up rows that fail before anything
// listens: each returns its own error and leaves the listen address free.
func TestR2B9ServeStartupErrors(t *testing.T) {
	for _, row := range []struct {
		name string
		set  func(t *testing.T, dataDir string) // serial: sets environment variables
		want string
	}{
		{
			name: "main.go:113-114 a setting config refuses",
			set:  func(t *testing.T, _ string) { t.Setenv("SESSION_TTL", "1s") },
			want: "SESSION_TTL",
		},
		{
			name: "main.go:119-120 the store cannot be opened",
			set: func(t *testing.T, _ string) {
				t.Setenv("DATABASE_URL", "sqlite:///proc/r2b9-no-such-dir/dispatch.db")
			},
			want: "sqlite",
		},
		{
			name: "main.go:125-126 the bootstrap account is refused by the store",
			set: func(t *testing.T, dataDir string) {
				// A trigger is the store refusing the insert for a reason that
				// is not ErrExists, which bootstrapAdmin must report.
				st, err := store.Open(context.Background(), "sqlite://"+filepath.Join(dataDir, "dispatch.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				if _, err := st.DB().ExecContext(context.Background(),
					`CREATE TRIGGER r2b9_refuse_users BEFORE INSERT ON users BEGIN SELECT RAISE(ABORT, 'r2b9 refuses every account'); END`); err != nil {
					t.Fatal(err)
				}
				t.Setenv("BOOTSTRAP_ADMIN_EMAIL", "admin@example.com")
				t.Setenv("BOOTSTRAP_ADMIN_PASSWORD", "a long enough password 1")
			},
			want: "bootstrap account",
		},
		{
			name: "main.go:128-130 the demo seed fails",
			set: func(t *testing.T, dataDir string) {
				st, err := store.Open(context.Background(), "sqlite://"+filepath.Join(dataDir, "dispatch.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				if _, err := st.DB().ExecContext(context.Background(),
					`ALTER TABLE workspaces RENAME TO workspaces_r2b9_hidden`); err != nil {
					t.Fatal(err)
				}
				t.Setenv("SEED_DEMO_DATA", "true")
			},
			want: "workspaces",
		},
		// main.go:135-136 (the bus cannot start) is not covered: a store
		// directory that makes bus.Start fail only fails after the embedded
		// server's own 30-second ready wait, and that is the only fault this
		// package can inject. Slowing every run by 30 s for two statements is
		// not worth it; a configurable ready timeout would be a product change.
	} {
		t.Run(row.name, func(t *testing.T) {
			r2b9Env(t)
			addr, dataDir := r2b9Local(t)
			row.set(t, dataDir)

			err := r2b9ServeRefused(t)
			if err == nil || !strings.Contains(err.Error(), row.want) {
				t.Fatalf("serve = %v; want an error containing %q", err, row.want)
			}
			if !r2b9NothingListens(t, addr) {
				t.Errorf("something is listening on %s after a failed start", addr)
			}
		})
	}

	// A "nothing was created" row would not prove anything here: DATABASE_URL
	// points away from DATA_DIR, so no store file under DATA_DIR is ever made
	// whatever serve does. The row above already pins 119-120.
}

// A listen address that is taken after config validation fails at net.Listen,
// after the store and the bus are up: the error is the bind, and the address
// is still someone else's.
func TestR2B9ServeListenAddressTaken(t *testing.T) {
	r2b9Env(t)
	addr, dataDir := r2b9Local(t)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	err = r2b9ServeRefused(t)
	if err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("serve = %v; want the bind error for %s", err, addr)
	}
	if !r2b9Opened(t, dataDir) {
		t.Error("the store was never opened: the failure was not after it")
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err != nil {
		t.Fatalf("the occupying listener is gone: %v", err)
	} else {
		c.Close()
	}
}

// SEED_DEMO_DATA loads the demo data into the empty store serve opened.
func TestR2B9ServeSeedsAnEmptyDatabase(t *testing.T) {
	r2b9Env(t)
	_, dataDir, _ := r2b9LocalHeld(t)
	t.Setenv("SEED_DEMO_DATA", "true")

	s := r2b9Start(t)
	if err := s.stop(); err != nil {
		t.Fatalf("serve returned %v on shutdown", err)
	}

	st, err := store.Open(context.Background(), "sqlite://"+filepath.Join(dataDir, "dispatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var n int
	if err := st.DB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM orgs WHERE id = ?`, "org_acme").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("org_acme rows = %d after a seeded start, want 1", n)
	}
}

// Zitadel mode starts with complete OIDC settings and the fake provider, with
// SESSION_SECRET unset (the warning) and with a valid one (the sealer).
func TestR2B9ServeZitadelStarts(t *testing.T) {
	provider := oidctest.New(t)
	for _, row := range []struct {
		name          string
		sessionSecret string
	}{
		{"main.go:142-144 SESSION_SECRET unset", ""},
		{"main.go:145-149 a valid SESSION_SECRET", strings.Repeat("s", 32)},
	} {
		t.Run(row.name, func(t *testing.T) {
			r2b9Env(t)
			r2b9LocalHeld(t)
			t.Setenv("AUTH_MODE", "zitadel")
			t.Setenv("OIDC_ISSUER", provider.Issuer())
			t.Setenv("OIDC_CLIENT_ID", "r2b9-client")
			t.Setenv("OIDC_CLIENT_SECRET", "r2b9-secret")
			t.Setenv("SESSION_SECRET", row.sessionSecret)

			stopLog := r2b9CaptureStderr(t)
			s := r2b9Start(t)
			base := "http://" + s.addr

			// The OIDC client exists only when the sealer was built: without
			// it the entry point is the not-enabled redirect.
			c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			res, err := c.Get(base + "/auth/oidc/login")
			if err != nil {
				t.Fatalf("GET /auth/oidc/login: %v", err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusFound {
				t.Fatalf("/auth/oidc/login = %d; want a redirect to the provider", res.StatusCode)
			}
			if loc := res.Header.Get("Location"); strings.Contains(loc, "zitadel_not_enabled") || !strings.HasPrefix(loc, provider.Issuer()) {
				t.Errorf("/auth/oidc/login went to %q; want the provider at %s, so the OIDC client was built", loc, provider.Issuer())
			}

			if err := s.stop(); err != nil {
				t.Fatalf("serve returned %v on shutdown", err)
			}
			logged := stopLog()
			warn := "SESSION_SECRET is not set"
			if row.sessionSecret == "" {
				if !strings.Contains(logged, warn) {
					t.Errorf("an unset SESSION_SECRET did not log %q: %q", warn, logged)
				}
			} else if strings.Contains(logged, warn) {
				t.Errorf("a set SESSION_SECRET still logged %q", warn)
			}
		})
	}
}

// r2b9KeysServer is a control plane's tunnel listener: TLS 1.3 on the CA that
// issued the service certificate, answering (or refusing) the key set. The
// counter is how many key-set requests it answered, so a row can prove dispatch
// asked instead of only that it did not complain.
func r2b9KeysServer(t *testing.T, cert, key string, status int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	hits := &atomic.Int64{}
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/control/v1/keys" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, `{"ok":true,"data":{"keys":[]}}`)
	}))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	s.StartTLS()
	return s, hits
}

// r2b9ControlPlane sets control-plane mode's four settings.
// serial: sets environment variables
func r2b9ControlPlane(t *testing.T, linkAddr, controlURL, cert, key string) {
	t.Helper()
	t.Setenv("VBCDX_LINK_ADDR", linkAddr)
	t.Setenv("VBCDX_CONTROL_URL", controlURL)
	t.Setenv("VBCDX_SERVICE_CERT", cert)
	t.Setenv("VBCDX_SERVICE_KEY", key)
}

// r2b9LinkNeedsAClientCert dials the link listener with no client certificate
// and reports whether the connection is refused: the server must not serve
// anything without vbcdx-control's certificate. A connection that is refused
// outright is a failure, not a refusal: then nothing is listening and the
// certificate check was never made.
func r2b9LinkNeedsAClientCert(t *testing.T, addr string) bool {
	t.Helper()
	c, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13})
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("nothing is listening on the link address %s, so the certificate check proved nothing: %v", addr, err)
		}
		return true
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: dispatch\r\n\r\n")); err != nil {
		return true
	}
	_, err = c.Read(make([]byte, 1))
	return err != nil
}

// r2b9ServiceAndControlFiles writes two leaves under one CA: the service
// identity dispatch serves with (vbcdx:service/dispatch) and vbcdx-control's
// client certificate, which the link listener must accept. serviceFiles makes
// a fresh CA per call, so it cannot produce this pair.
func r2b9ServiceAndControlFiles(t *testing.T) (serviceCert, serviceKey, controlCert, controlKey string) {
	t.Helper()
	dir := t.TempDir()
	caPub, caKey, _ := ed25519.GenerateKey(rand.Reader)
	caT := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "r2b9 CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caT, caT, caPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	issue := func(name, uri string, serial int64) (cert, key string) {
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		u, _ := url.Parse(uri)
		leafT := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			URIs: []*url.URL{u}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
		der, err := x509.CreateCertificate(rand.Reader, leafT, ca, pub, caKey)
		if err != nil {
			t.Fatal(err)
		}
		pk, _ := x509.MarshalPKCS8PrivateKey(priv)
		cert, key = filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
		chain := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})...)
		if err := os.WriteFile(cert, chain, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}), 0o600); err != nil {
			t.Fatal(err)
		}
		return cert, key
	}
	serviceCert, serviceKey = issue("service", vbcdx.ServiceURI, 2)
	controlCert, controlKey = issue("control", vbcdx.ControlURI, 3)
	return
}

// r2b9CA is the control CA from a serviceFiles chain.
func r2b9CA(t *testing.T, chainFile string) *x509.CertPool {
	t.Helper()
	b, err := os.ReadFile(chainFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	for block, rest := pem.Decode(b); block != nil; block, rest = pem.Decode(rest) {
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		pool.AddCert(c)
	}
	return pool
}

// r2b9LinkServesAControlCert dials the link listener with vbcdx-control's
// certificate and reports whether the handler answered over TLS.
func r2b9LinkServesAControlCert(t *testing.T, addr, cert, key string) bool {
	t.Helper()
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := tls.Dial("tcp", addr, &tls.Config{
		MinVersion:   tls.VersionTLS13,
		RootCAs:      r2b9CA(t, cert),
		Certificates: []tls.Certificate{pair},
	})
	if err != nil {
		t.Logf("r2b9: control-cert dial: %v", err)
		return false
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("GET /r2b9 HTTP/1.1\r\nHost: dispatch\r\n\r\n")); err != nil {
		t.Logf("r2b9: control-cert write: %v", err)
		return false
	}
	_, err = c.Read(make([]byte, 1))
	if err != nil {
		t.Logf("r2b9: control-cert read: %v", err)
	}
	return err == nil
}

// Control-plane mode fetches the control plane's keys and serves the link
// listener with the service certificate; with the keys unreachable or refused
// it starts anyway and says so; with the link address taken it fails.
func TestR2B9ControlPlaneMode(t *testing.T) {
	t.Run("main.go:203-228 the keys are reachable and the link listener serves", func(t *testing.T) {
		r2b9Env(t)
		r2b9LocalHeld(t)
		cert, key, controlCert, controlKey := r2b9ServiceAndControlFiles(t)
		keys, keyHits := r2b9KeysServer(t, cert, key, http.StatusOK)
		defer keys.Close()
		linkAddr, heldLink := holdListen(t)
		r2b9ControlPlane(t, linkAddr, keys.URL, cert, key)

		log := r2b9CaptureLog(t)
		s := r2b9Start(t)
		log.waitFor(s, "control-plane mode: link listening")
		if !r2b9LinkNeedsAClientCert(t, s.linkAddr) {
			t.Error("the link listener answered a client with no certificate")
		}
		if !r2b9LinkServesAControlCert(t, s.linkAddr, controlCert, controlKey) {
			t.Error("the link listener did not answer vbcdx-control's certificate over TLS")
		}
		if n := keyHits.Load(); n == 0 {
			t.Error("the control plane was never asked for its key set")
		}
		logged := log.stop()
		// The fetch succeeded, so the start must not have logged the
		// unreachable warning: that is what makes this row the reachable case.
		if strings.Contains(logged, "keys are not reachable yet") {
			t.Errorf("a reachable control plane still logged the warning: %q", logged)
		}
		if err := s.stop(); err != nil {
			t.Fatalf("serve returned %v on shutdown (187-188)", err)
		}
		if !heldLink.wasClosed() {
			t.Error("the link listener is still serving after a clean shutdown (187-188)")
		}
		// jwks being discarded after the fetch is covered but not pinned: that
		// needs a request carrying a signed assertion, which is
		// internal/vbcdx's surface, not this package's.
	})

	for _, row := range []struct {
		name   string
		server func(t *testing.T, cert, key string) (*httptest.Server, *atomic.Int64)
	}{
		{
			name: "main.go:208-211 the control plane's keys are not reachable",
			server: func(t *testing.T, _, _ string) (*httptest.Server, *atomic.Int64) {
				// Its own certificate: not one the control CA signed.
				return httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})), &atomic.Int64{}
			},
		},
		{
			name: "main.go:208-211 the control plane answers 500 to the key set",
			server: func(t *testing.T, cert, key string) (*httptest.Server, *atomic.Int64) {
				return r2b9KeysServer(t, cert, key, http.StatusInternalServerError)
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			r2b9Env(t)
			r2b9LocalHeld(t)
			dir := t.TempDir()
			cert, key := serviceFiles(t, dir, vbcdx.ServiceURI)
			keys, _ := row.server(t, cert, key)
			defer keys.Close()
			linkAddr, _ := holdListen(t)
			r2b9ControlPlane(t, linkAddr, keys.URL, cert, key)

			stopLog := r2b9CaptureStderr(t)
			s := r2b9Start(t)
			if err := s.stop(); err != nil {
				t.Fatalf("serve must start and stop cleanly with no key set: %v", err)
			}
			if logged := stopLog(); !strings.Contains(logged, "keys are not reachable yet") {
				t.Errorf("a start without a key set did not log the warning: %q", logged)
			}
		})
	}

	t.Run("main.go:173-174,221-222 the link address is taken", func(t *testing.T) {
		r2b9Env(t)
		r2b9Local(t)
		dir := t.TempDir()
		cert, key := serviceFiles(t, dir, vbcdx.ServiceURI)
		keys, _ := r2b9KeysServer(t, cert, key, http.StatusOK)
		defer keys.Close()
		linkAddr := freeAddr(t)
		ln, err := net.Listen("tcp", linkAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		r2b9ControlPlane(t, linkAddr, keys.URL, cert, key)

		err = r2b9ServeRefused(t)
		if err == nil || !strings.Contains(err.Error(), "address already in use") {
			t.Fatalf("serve = %v; want the link listener's bind error", err)
		}
	})
}

// r2b9BootstrapStore is the slice of the store bootstrapAdmin uses, with the
// failure of each method chosen by the row.
type r2b9BootstrapStore struct {
	count     int
	countErr  error
	createErr error
}

func (f r2b9BootstrapStore) CountUsers(context.Context) (int, error) {
	return f.count, f.countErr
}

func (f r2b9BootstrapStore) CreateLocalUser(context.Context, string, string, string) (store.User, error) {
	return store.User{}, f.createErr
}

// bootstrapAdmin returns the count error as it is and wraps a create error.
func TestR2B9BootstrapAdminStoreErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	boot := config.Bootstrap{Email: "admin@example.com", Name: "Admin", Password: "a long enough password 1"}
	countErr := errors.New("r2b9 count failed")
	createErr := errors.New("r2b9 create failed")

	if err := bootstrapAdmin(ctx, r2b9BootstrapStore{countErr: countErr}, boot, log); !errors.Is(err, countErr) {
		t.Errorf("main.go:247-248: bootstrapAdmin = %v; want the CountUsers error unchanged", err)
	}
	err := bootstrapAdmin(ctx, r2b9BootstrapStore{createErr: createErr}, boot, log)
	if !errors.Is(err, createErr) || !strings.Contains(err.Error(), "bootstrap account") {
		t.Errorf("main.go:262-263: bootstrapAdmin = %v; want the create error wrapped as %q", err, "bootstrap account")
	}
}

// createLocalUser refuses a malformed email and a password auth refuses, and
// returns the store's error for an account it would not create.
func TestR2B9CreateLocalUserRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, row := range []struct {
		name, email, password string
		store                 r2b9BootstrapStore
		want                  string
	}{
		{"main.go:271-272 an email with no @", "not-an-email", "a long enough password 1", r2b9BootstrapStore{}, "isn't valid"},
		{"main.go:274-275 a password auth refuses", "a@example.com", "short", r2b9BootstrapStore{}, "at least"},
		{"main.go:283-289 the store's error", "a@example.com", "a long enough password 1",
			r2b9BootstrapStore{createErr: errors.New("r2b9 create failed")}, "r2b9 create failed"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			_, err := createLocalUser(ctx, row.store, row.email, "Name", row.password)
			if err == nil || !strings.Contains(err.Error(), row.want) {
				t.Fatalf("createLocalUser = %v; want an error containing %q", err, row.want)
			}
		})
	}
}

// `dispatch user create` reports the config error, the store's open error, and
// a duplicate account, each as it happened.
func TestR2B9UserCreateCommandErrors(t *testing.T) {
	const stdin = "a long enough password 1\n"
	for _, row := range []struct {
		name string
		set  func(t *testing.T, dataDir string) // serial: sets environment variables
		want string
	}{
		{
			name: "main.go:334-335 a setting config refuses",
			set:  func(t *testing.T, _ string) { t.Setenv("SESSION_TTL", "1s") },
			want: "SESSION_TTL",
		},
		{
			name: "main.go:338-339 the store cannot be opened",
			set: func(t *testing.T, _ string) {
				t.Setenv("DATABASE_URL", "sqlite:///proc/r2b9-no-such-dir/dispatch.db")
			},
			want: "sqlite",
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			r2b9Env(t)
			_, dataDir := r2b9Local(t)
			row.set(t, dataDir)
			err := run(context.Background(),
				[]string{"user", "create", "--email", "a@example.com", "--password-stdin"},
				strings.NewReader(stdin), io.Discard, nil)
			if err == nil || !strings.Contains(err.Error(), row.want) {
				t.Fatalf("user create = %v; want an error containing %q", err, row.want)
			}
		})
	}

	t.Run("main.go:342-343 the account already exists", func(t *testing.T) {
		r2b9Env(t)
		r2b9Local(t)
		args := []string{"user", "create", "--email", "a@example.com", "--password-stdin"}
		if err := run(context.Background(), args, strings.NewReader(stdin), io.Discard, nil); err != nil {
			t.Fatal(err)
		}
		err := run(context.Background(), args, strings.NewReader(stdin), io.Discard, nil)
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("the second user create = %v; want the exists refusal", err)
		}
	})
}

// seedIfEmpty reports the count query failing and the fixture load failing.
func TestR2B9SeedIfEmptyErrors(t *testing.T) {
	for _, row := range []struct {
		name, table   string // the table renamed out from under the seed
		want, notWant string
	}{
		// The count's error is the bare query error; the fixture's carries its
		// "fixture <table>" prefix, so the two branches are told apart.
		{"main.go:353-354 the organization count fails", "orgs", "no such table: orgs", "fixture"},
		{"main.go:361-362 the demo fixture cannot be loaded", "workspaces", "fixture workspaces", ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			r2b9Env(t)
			_, dataDir := r2b9Local(t)
			url := "sqlite://" + filepath.Join(dataDir, "dispatch.db")
			st, err := store.Open(context.Background(), url)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.DB().ExecContext(context.Background(),
				"ALTER TABLE "+row.table+" RENAME TO "+row.table+"_r2b9_hidden"); err != nil {
				st.Close()
				t.Fatal(err)
			}
			st.Close()

			// serve's own path owns the store; open one here it can use.
			st2, err := store.Open(context.Background(), url)
			if err != nil {
				t.Fatal(err)
			}
			defer st2.Close()
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			err = seedIfEmpty(context.Background(), st2, log)
			if err == nil || !strings.Contains(err.Error(), row.want) {
				t.Fatalf("seedIfEmpty = %v; want an error containing %q", err, row.want)
			}
			if row.notWant != "" && strings.Contains(err.Error(), row.notWant) {
				t.Fatalf("seedIfEmpty = %v; the count failed before the fixture was reached, so the error must not name %q", err, row.notWant)
			}
			if n, cerr := st2.CountOrgs(context.Background()); cerr == nil && n != 0 {
				t.Errorf("a failed seed left %d organizations", n)
			}
		})
	}
}

// `dispatch seed` reports the config error, the store's open error, and a
// fixture load that fails.
func TestR2B9SeedCommandErrors(t *testing.T) {
	for _, row := range []struct {
		name string
		set  func(t *testing.T, dataDir string) // serial: sets environment variables
		want string
	}{
		{
			name: "main.go:373-374 a setting config refuses",
			set:  func(t *testing.T, _ string) { t.Setenv("SESSION_TTL", "1s") },
			want: "SESSION_TTL",
		},
		{
			name: "main.go:377-378 the store cannot be opened",
			set: func(t *testing.T, _ string) {
				t.Setenv("DATABASE_URL", "sqlite:///proc/r2b9-no-such-dir/dispatch.db")
			},
			want: "sqlite",
		},
		{
			name: "main.go:382-383 the demo fixture cannot be loaded",
			set: func(t *testing.T, dataDir string) {
				st, err := store.Open(context.Background(), "sqlite://"+filepath.Join(dataDir, "dispatch.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				if _, err := st.DB().ExecContext(context.Background(),
					`ALTER TABLE workspaces RENAME TO workspaces_r2b9_hidden`); err != nil {
					t.Fatal(err)
				}
			},
			want: "workspaces",
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			r2b9Env(t)
			_, dataDir := r2b9Local(t)
			row.set(t, dataDir)
			err := run(context.Background(), []string{"seed"}, nil, io.Discard, nil)
			if err == nil || !strings.Contains(err.Error(), row.want) {
				t.Fatalf("seed = %v; want an error containing %q", err, row.want)
			}
		})
	}
}

// healthcheck dials config.go's default 127.0.0.1:8080 when LISTEN_ADDR is
// empty, and prefixes a bare :port with the loopback host, which the request's
// Host header shows.
func TestR2B9HealthcheckAddress(t *testing.T) {
	t.Run("main.go:395-396 LISTEN_ADDR empty uses the default", func(t *testing.T) {
		// serial: sets environment variables
		r2b9Env(t)
		ln, err := net.Listen("tcp", "127.0.0.1:8080")
		if err != nil {
			t.Fatalf("the healthcheck default port is taken on this host, so this row cannot be proved here: %v", err)
		}
		var hits atomic.Int64
		var host atomic.Value
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			host.Store(r.Host)
			w.WriteHeader(http.StatusOK)
		})}
		go srv.Serve(ln)
		t.Cleanup(func() { srv.Close() })
		t.Setenv("LISTEN_ADDR", "")
		if err := healthcheck(context.Background()); err != nil {
			t.Fatalf("healthcheck = %v; want it to reach 127.0.0.1:8080", err)
		}
		if hits.Load() == 0 {
			t.Error("the default address was not the one dialed")
		}
		if got, _ := host.Load().(string); got != "127.0.0.1:8080" {
			t.Errorf("the server saw Host %q; want 127.0.0.1:8080", got)
		}
	})

	t.Run("main.go:398-399 a bare :port gets the loopback host", func(t *testing.T) {
		// serial: sets environment variables
		r2b9Env(t)
		var hits atomic.Int64
		var host atomic.Value
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			host.Store(r.Host)
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()
		_, port, err := net.SplitHostPort(strings.TrimPrefix(ts.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("LISTEN_ADDR", ":"+port)
		if err := healthcheck(context.Background()); err != nil {
			t.Fatalf("healthcheck = %v; want it to reach 127.0.0.1:%s", err, port)
		}
		if hits.Load() == 0 {
			t.Error("the bare :port form was not turned into a host:port dial")
		}
		// The prefix is observable even though both forms reach the same
		// listener: without it the request carries Host ":port".
		if got, _ := host.Load().(string); got != "127.0.0.1:"+port {
			t.Errorf("the server saw Host %q; want 127.0.0.1:%s, so the bare :port was not turned into a loopback host", got, port)
		}
	})
}

// healthcheck passes on 200 and reports any other status by its name.
func TestR2B9HealthcheckStatus(t *testing.T) {
	for _, row := range []struct {
		name   string
		status int
		want   string
	}{
		{"main.go:414-418 200 is a pass", http.StatusOK, ""},
		{"main.go:416-417 500 is an error naming the status", http.StatusInternalServerError, "healthz returned 500"},
	} {
		t.Run(row.name, func(t *testing.T) {
			// serial: sets environment variables
			r2b9Env(t)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(row.status)
			}))
			defer ts.Close()
			t.Setenv("LISTEN_ADDR", strings.TrimPrefix(ts.URL, "http://"))
			err := healthcheck(context.Background())
			if row.want == "" {
				if err != nil {
					t.Fatalf("healthcheck = %v; want nil for 200", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), row.want) {
				t.Fatalf("healthcheck = %v; want an error containing %q", err, row.want)
			}
		})
	}
}

// A usageError keeps its cause for errors.Is, and a nil error is exit 0.
func TestR2B9UsageErrorUnwrapAndExitCode(t *testing.T) {
	t.Parallel()
	cause := errors.New("r2b9 cause")
	e := usageError{err: cause}
	if got := errors.Unwrap(e); !errors.Is(got, cause) {
		t.Errorf("cli.go:23: Unwrap = %v; want the cause", got)
	}
	if !errors.As(error(e), new(usageError)) {
		t.Error("cli.go:22: errors.As did not find the usageError")
	}
	if got := exitCode(nil); got != 0 {
		t.Errorf("cli.go:29-30: exitCode(nil) = %d; want 0", got)
	}
	if got := exitCode(e); got != exitUsage {
		t.Errorf("exitCode(usageError) = %d; want %d", got, exitUsage)
	}
}

// flagProblem falls back to "bad flags" for an error it does not recognise,
// and never repeats the error's text.
func TestR2B9FlagProblemFallback(t *testing.T) {
	t.Parallel()
	got := flagProblem(errors.New("r2b9-pasted-secret"))
	if got != "bad flags" {
		t.Fatalf("flagProblem = %q; want %q", got, "bad flags")
	}
}

// link csr reports a key path write failure, and removes the key again when
// the CSR cannot be written.
func TestR2B9LinkCSRWriteFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	missing := filepath.Join(dir, "no-such-dir")

	t.Run("link.go:39-40 the key cannot be written", func(t *testing.T) {
		t.Parallel()
		csr := filepath.Join(dir, "link.csr")
		err := run(ctx, []string{"link", "csr", "--key-out", filepath.Join(missing, "link.key"), "--csr-out", csr}, nil, io.Discard, nil)
		if err == nil {
			t.Fatal("link csr wrote a key into a directory that does not exist")
		}
		if _, err := os.Stat(csr); err == nil {
			t.Error("the CSR was written although the key was not")
		}
	})

	t.Run("link.go:42-44 the CSR cannot be written and the key is removed", func(t *testing.T) {
		t.Parallel()
		key := filepath.Join(dir, "kept.key")
		err := run(ctx, []string{"link", "csr", "--key-out", key, "--csr-out", filepath.Join(missing, "link.csr")}, nil, io.Discard, nil)
		if err == nil {
			t.Fatal("link csr wrote a CSR into a directory that does not exist")
		}
		if _, err := os.Stat(key); err == nil {
			t.Error("the key file was left behind after the CSR failed")
		}
	})
}

// r2b9ErrReader is a stdin whose read fails for a reason that is not io.EOF.
type r2b9ErrReader struct{ err error }

func (r r2b9ErrReader) Read([]byte) (int, error) { return 0, r.err }

// readPassword from stdin returns a read error that is not io.EOF as it is.
func TestR2B9ReadPasswordStdinError(t *testing.T) {
	t.Parallel()
	readErr := errors.New("r2b9 read failed")
	_, err := readPassword(r2b9ErrReader{err: readErr}, io.Discard, true)
	if !errors.Is(err, readErr) {
		t.Fatalf("password.go:23-24: readPassword = %v; want the reader's error", err)
	}
}

// A reader whose read ends without an error yields the line as it is.
func TestR2B9ReadPasswordEOFIsNotAnError(t *testing.T) {
	t.Parallel()
	got, err := readPassword(strings.NewReader("a password with no newline"), io.Discard, true)
	if err != nil || got != "a password with no newline" {
		t.Fatalf("readPassword = %q, %v; want the line and no error", got, err)
	}
}
