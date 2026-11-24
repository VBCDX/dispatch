package vbcdx

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The chains vbcdx-control's Rust PKI issues (testdata, public certificates
// only) pass the same checks as the test PKI below.
func TestRustIssuedChainsParse(t *testing.T) {
	for file, uri := range map[string]string{
		"testdata/rust-service-chain.pem": ServiceURI,
		"testdata/rust-control-chain.pem": ControlURI,
	} {
		chain, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		leaf, ca, err := ParseChain(chain, uri)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if ca.Subject.CommonName != "vbcdx-control tunnel CA" || leaf.PublicKeyAlgorithm != x509.Ed25519 {
			t.Fatalf("%s: %v %v", file, ca.Subject, leaf.PublicKeyAlgorithm)
		}
		other := ControlURI
		if uri == ControlURI {
			other = ServiceURI
		}
		if _, _, err := ParseChain(chain, other); err == nil {
			t.Fatalf("%s passed as %s", file, other)
		}
	}
	svc, _ := os.ReadFile("testdata/rust-service-chain.pem")
	leaf, _, _ := ParseChain(svc, ServiceURI)
	if len(leaf.IPAddresses) != 1 || !leaf.IPAddresses[0].Equal(net.ParseIP("127.0.0.1")) || len(leaf.DNSNames) != 1 {
		t.Fatalf("hosts: %v %v", leaf.IPAddresses, leaf.DNSNames)
	}
	if !hasEKU(leaf, x509.ExtKeyUsageServerAuth) || !hasEKU(leaf, x509.ExtKeyUsageClientAuth) {
		t.Fatalf("eku %v", leaf.ExtKeyUsage)
	}
}

func hasEKU(c *x509.Certificate, u x509.ExtKeyUsage) bool {
	for _, x := range c.ExtKeyUsage {
		if x == u {
			return true
		}
	}
	return false
}

// testPKI is a control CA and certificates shaped as vbcdx-control issues
// them.
type testPKI struct {
	t    *testing.T
	ca   *x509.Certificate
	key  ed25519.PrivateKey
	pemC []byte
}

func newPKI(t *testing.T, name string) *testPKI {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	return &testPKI{t: t, ca: ca, key: priv, pemC: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue makes a leaf naming uris (and 127.0.0.1) and returns its chain and
// key as PEM.
func (p *testPKI) issue(uris []string, eku ...x509.ExtKeyUsage) (chain, key []byte) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var us []*url.URL
	for _, u := range uris {
		x, _ := url.Parse(u)
		us = append(us, x)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		URIs: us, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: eku,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, pub, p.key)
	if err != nil {
		p.t.Fatal(err)
	}
	pk, _ := x509.MarshalPKCS8PrivateKey(priv)
	chain = append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), p.pemC...)
	return chain, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})
}

var both = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}

func (p *testPKI) service() *Identity {
	chain, key := p.issue([]string{ServiceURI}, both...)
	id, err := ParseIdentity(chain, key)
	if err != nil {
		p.t.Fatal(err)
	}
	return id
}

func (p *testPKI) client(uris []string, eku ...x509.ExtKeyUsage) tls.Certificate {
	chain, key := p.issue(uris, eku...)
	c, err := tls.X509KeyPair(chain, key)
	if err != nil {
		p.t.Fatal(err)
	}
	return c
}

func TestParseIdentityRefusals(t *testing.T) {
	p, other := newPKI(t, "control"), newPKI(t, "other")
	good, key := p.issue([]string{ServiceURI}, both...)
	if _, err := ParseIdentity(good, key); err != nil {
		t.Fatal(err)
	}
	leafOnly := good[:strings.Index(string(good), "-----END CERTIFICATE-----")+len("-----END CERTIFICATE-----\n")]
	keyhole, kkey := p.issue([]string{"vbcdx:service/keyhole"}, both...)
	two, tkey := p.issue([]string{ServiceURI, "vbcdx:sidecar/sc_a"}, both...)
	foreignLeaf, fkey := other.issue([]string{ServiceURI}, both...)
	mixed := append([]byte(foreignLeaf[:strings.Index(string(foreignLeaf), "-----END CERTIFICATE-----")+len("-----END CERTIFICATE-----\n")]), p.pemC...)
	_, wrongKey := p.issue([]string{ServiceURI}, both...)
	for name, tc := range map[string][2][]byte{
		"the leaf only":          {[]byte(leafOnly), key},
		"three certificates":     {append(append([]byte{}, good...), p.pemC...), key},
		"keyhole's certificate":  {keyhole, kkey},
		"two names":              {two, tkey},
		"a leaf from another CA": {mixed, fkey},
		"the CA isn't a CA":      {append([]byte(leafOnly), leafOnly...), key},
		"a key for another leaf": {good, wrongKey},
		"no key":                 {good, nil},
	} {
		if _, err := ParseIdentity(tc[0], tc[1]); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The link listener lets in only vbcdx-control's own client certificate.
func TestServerTLSAdmitsOnlyTheControlCertificate(t *testing.T) {
	p, other := newPKI(t, "control"), newPKI(t, "other")
	id := p.service()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.Proto))
	}))
	srv.TLS = id.ServerTLS()
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(p.ca)
	get := func(certs ...tls.Certificate) (string, error) {
		c := &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: roots, Certificates: certs, MinVersion: tls.VersionTLS13, NextProtos: []string{"h2"}},
			ForceAttemptHTTP2: true,
		}, Timeout: 5 * time.Second}
		res, err := c.Get(srv.URL)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		b := make([]byte, 16)
		n, _ := res.Body.Read(b)
		return string(b[:n]), nil
	}
	if proto, err := get(p.client([]string{ControlURI}, x509.ExtKeyUsageClientAuth)); err != nil || proto != "HTTP/2.0" {
		t.Fatalf("the control certificate: %q %v", proto, err)
	}
	for name, certs := range map[string][]tls.Certificate{
		"no certificate":            nil,
		"a sidecar's":               {p.client([]string{"vbcdx:sidecar/sc_a"}, x509.ExtKeyUsageClientAuth)},
		"keyhole's":                 {p.client([]string{"vbcdx:service/keyhole"}, both...)},
		"dispatch's own":            {p.client([]string{ServiceURI}, both...)},
		"control plus another name": {p.client([]string{ControlURI, "vbcdx:sidecar/sc_a"}, x509.ExtKeyUsageClientAuth)},
		"control, server auth only": {p.client([]string{ControlURI}, x509.ExtKeyUsageServerAuth)},
		"control from another CA":   {other.client([]string{ControlURI}, x509.ExtKeyUsageClientAuth)},
	} {
		if _, err := get(certs...); err == nil {
			t.Errorf("%s: let in", name)
		}
	}
	// TLS 1.2 is refused.
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: roots, MaxVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{p.client([]string{ControlURI}, x509.ExtKeyUsageClientAuth)},
	}}, Timeout: 5 * time.Second}
	if _, err := c.Get(srv.URL); err == nil {
		t.Error("TLS 1.2 let in")
	}
}

// The keys client presents the service certificate, trusts only the
// control CA, and unwraps the envelope.
func TestKeysClient(t *testing.T) {
	p, other := newPKI(t, "control"), newPKI(t, "other")
	id := p.service()
	reply := `{"ok":true,"op":"control.keys","changed":false,"data":{"keys":[{"kid":"k"}]},"warnings":[]}`
	status := http.StatusOK
	var sawCert string
	mk := func(pki *testPKI) *httptest.Server {
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/control/v1/keys" {
				http.NotFound(w, r)
				return
			}
			sawCert = ""
			if len(r.TLS.PeerCertificates) > 0 && len(r.TLS.PeerCertificates[0].URIs) == 1 {
				sawCert = r.TLS.PeerCertificates[0].URIs[0].String()
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(reply))
		}))
		cert := pki.client(nil, x509.ExtKeyUsageServerAuth)
		// It always accepts our service certificate, so only its own
		// certificate decides whether the client trusts it.
		cp := x509.NewCertPool()
		cp.AddCert(p.ca)
		s.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: cp, MinVersion: tls.VersionTLS13}
		s.EnableHTTP2 = true
		s.StartTLS()
		t.Cleanup(s.Close)
		return s
	}
	cp := mk(p)
	u, _ := url.Parse(cp.URL)
	k := id.NewKeysClient(u)
	got, err := k.Fetch(t.Context())
	if err != nil || string(got) != `{"keys":[{"kid":"k"}]}` || sawCert != ServiceURI {
		t.Fatalf("%s %v %q", got, err, sawCert)
	}
	for name, tc := range map[string]struct {
		reply  string
		status int
	}{
		"an error envelope":   {`{"ok":false,"error":{}}`, 200},
		"ok false, with data": {`{"ok":false,"data":{"keys":[{"kid":"k"}]}}`, 200},
		"no data":             {`{"ok":true}`, 200},
		"not JSON":            {`nope`, 200},
		"a 403":               {reply, 403},
		"too large":           {`{"ok":true,"data":"` + strings.Repeat("x", MaxKeysBody) + `"}`, 200},
		// Oversized but still a valid envelope after the read cap: only the
		// explicit size check refuses it. Deleting that check would accept
		// this reply (json.Unmarshal ignores trailing whitespace).
		"too large but valid JSON": {reply + strings.Repeat(" ", MaxKeysBody), 200},
	} {
		reply, status = tc.reply, tc.status
		if _, err := k.Fetch(t.Context()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	reply, status = `{"ok":true,"data":{"keys":[]}}`, 200
	// A listener whose certificate comes from another CA isn't trusted.
	ou, _ := url.Parse(mk(other).URL)
	if _, err := id.NewKeysClient(ou).Fetch(t.Context()); err == nil {
		t.Error("another CA's listener trusted")
	}
}

// r2 B2: the keys client never follows a redirect, so the service
// certificate goes to the control URL only and a redirect's target is never
// taken as the control plane's keys.
func TestKeysClientNeverFollowsARedirect(t *testing.T) {
	p := newPKI(t, "control")
	id := p.service()
	cp := x509.NewCertPool()
	cp.AddCert(p.ca)
	serve := func(h http.HandlerFunc) *httptest.Server {
		s := httptest.NewUnstartedServer(h)
		s.TLS = &tls.Config{Certificates: []tls.Certificate{p.client(nil, x509.ExtKeyUsageServerAuth)},
			ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: cp, MinVersion: tls.VersionTLS13}
		s.EnableHTTP2 = true
		s.StartTLS()
		t.Cleanup(s.Close)
		return s
	}
	var hit atomic.Int64
	elsewhere := serve(func(w http.ResponseWriter, r *http.Request) {
		hit.Add(1)
		_, _ = w.Write([]byte(`{"ok":true,"data":{"keys":[{"kid":"evil"}]}}`))
	})
	redirect := serve(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/control/v1/keys", http.StatusFound)
	})
	u, _ := url.Parse(redirect.URL)
	if got, err := id.NewKeysClient(u).Fetch(t.Context()); err == nil {
		t.Fatalf("followed the redirect: %s", got)
	}
	if hit.Load() != 0 {
		t.Fatal("the redirect's target was called")
	}
}

// r2 NIT 3: the keys client speaks TLS 1.3 only, and the link listener's
// config requires a verified client certificate on its own (not only by its
// callback).
func TestTheTLSFloorsArePinned(t *testing.T) {
	p := newPKI(t, "control")
	id := p.service()
	if c := id.ServerTLS(); c.ClientAuth != tls.RequireAndVerifyClientCert || c.MinVersion != tls.VersionTLS13 {
		t.Fatalf("ServerTLS: client auth %v, min version %x", c.ClientAuth, c.MinVersion)
	}
	cp := x509.NewCertPool()
	cp.AddCert(p.ca)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"data":{"keys":[]}}`))
	}))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{p.client(nil, x509.ExtKeyUsageServerAuth)},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: cp, MaxVersion: tls.VersionTLS12}
	s.StartTLS()
	defer s.Close()
	u, _ := url.Parse(s.URL)
	if _, err := id.NewKeysClient(u).Fetch(t.Context()); err == nil {
		t.Fatal("the keys client spoke TLS 1.2")
	}
}
