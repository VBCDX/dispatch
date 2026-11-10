package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/vbcdx"
)

// serviceFiles writes a chain (leaf naming uri, then a CA) and the leaf's key,
// shaped as `vbcdx-control services add dispatch` issues them.
func serviceFiles(t *testing.T, dir, uri string) (cert, key string) {
	t.Helper()
	caPub, caKey, _ := ed25519.GenerateKey(rand.Reader)
	caT := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caT, caT, caPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	u, _ := url.Parse(uri)
	leafT := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		URIs: []*url.URL{u}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leafT, ca, pub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pk, _ := x509.MarshalPKCS8PrivateKey(priv)
	cert, key = filepath.Join(dir, "link.crt"), filepath.Join(dir, "link.key")
	chain := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})...)
	os.WriteFile(cert, chain, 0o644)
	os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}), 0o600)
	return cert, key
}

func controlPlaneEnv(t *testing.T, cert, key string) {
	t.Setenv("VBCDX_LINK_ADDR", "127.0.0.1:8443")
	t.Setenv("VBCDX_CONTROL_URL", "https://127.0.0.1:9443")
	t.Setenv("VBCDX_SERVICE_CERT", cert)
	t.Setenv("VBCDX_SERVICE_KEY", key)
}

func TestCheckValidatesWhatServeWouldStartWithAndStartsNothing(t *testing.T) {
	ctx := context.Background()
	serve := func(context.Context) error { t.Fatal("the server started"); return nil }
	check := func() (string, error) {
		var out bytes.Buffer
		err := run(ctx, []string{"check"}, strings.NewReader(""), &out, serve)
		return out.String(), err
	}
	t.Setenv("LISTEN_ADDR", "127.0.0.1:8080")
	if out, err := check(); err != nil || out != "dispatch check: ok (standalone, listen 127.0.0.1:8080)\n" {
		t.Fatalf("standalone: %q, %v", out, err)
	}

	dir := t.TempDir()
	cert, key := serviceFiles(t, dir, vbcdx.ServiceURI)
	controlPlaneEnv(t, cert, key)
	out, err := check()
	if err != nil || !strings.HasPrefix(out, "dispatch check: ok (control-plane mode, listen 127.0.0.1:8080, link 127.0.0.1:8443, control https://127.0.0.1:9443") {
		t.Fatalf("control-plane mode: %q, %v", out, err)
	}

	// Each refusal is the check it targets.
	otherCert, _ := serviceFiles(t, t.TempDir(), "vbcdx:service/keyhole")
	_, strayKey := serviceFiles(t, t.TempDir(), vbcdx.ServiceURI)
	for name, c := range map[string]struct {
		cert, key, want string
		env             map[string]string
	}{
		"a missing certificate":                    {filepath.Join(dir, "none.crt"), key, "no such file", nil},
		"a missing key":                            {cert, filepath.Join(dir, "none.key"), "no such file", nil},
		"another service's cert":                   {otherCert, key, "control-plane mode", nil},
		"a key that isn't the cert's":              {cert, strayKey, "service key", nil},
		"control-plane settings half set":          {cert, key, "or none", map[string]string{"VBCDX_CONTROL_URL": ""}},
		"a bad setting outside control-plane mode": {cert, key, "SESSION_TTL", map[string]string{"SESSION_TTL": "1s"}},
	} {
		t.Run(name, func(t *testing.T) {
			controlPlaneEnv(t, c.cert, c.key)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			if out, err := check(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("out %q, err %v; want an error containing %q", out, err, c.want)
			}
		})
	}
	if err := run(ctx, []string{"check", "extra"}, strings.NewReader(""), &bytes.Buffer{}, serve); err == nil {
		t.Fatal("check took an argument")
	}
}

// --env-file reads the unit's EnvironmentFile, so the installer checks what the
// unit will run with.
func TestCheckEnvFile(t *testing.T) {
	ctx := context.Background()
	serve := func(context.Context) error { t.Fatal("the server started"); return nil }
	dir := t.TempDir()
	cert, key := serviceFiles(t, dir, vbcdx.ServiceURI)
	env := filepath.Join(dir, "dispatch.env")
	t.Setenv("LISTEN_ADDR", "")
	for _, k := range []string{"VBCDX_LINK_ADDR", "VBCDX_CONTROL_URL", "VBCDX_SERVICE_CERT", "VBCDX_SERVICE_KEY"} {
		t.Setenv(k, "")
	}
	os.WriteFile(env, []byte("# Written by vbcdx install service dispatch-server\n\n; also a comment\nLISTEN_ADDR=127.0.0.1:9090\n"+
		"VBCDX_LINK_ADDR=127.0.0.1:8443\nVBCDX_CONTROL_URL=https://127.0.0.1:9443\n"+
		"VBCDX_SERVICE_CERT="+cert+"\nVBCDX_SERVICE_KEY="+key+"\n"), 0o640)
	var out bytes.Buffer
	if err := run(ctx, []string{"check", "--env-file", env}, strings.NewReader(""), &out, serve); err != nil ||
		!strings.HasPrefix(out.String(), "dispatch check: ok (control-plane mode, listen 127.0.0.1:9090, link 127.0.0.1:8443") {
		t.Fatalf("out %q, err %v", out.String(), err)
	}
	for name, body := range map[string]string{
		"no equals sign": "LISTEN_ADDR\n",
		"a quoted value": "SESSION_SECRET=\"0123456789abcdef0123456789abcdef\"\n",
		"a bad key":      "LISTEN-ADDR=:1\n",
		"a digit first":  "1X=y\n",
		"an empty key":   "=y\n",
	} {
		t.Run(name, func(t *testing.T) {
			bad := filepath.Join(t.TempDir(), "bad.env")
			os.WriteFile(bad, []byte("# ok\n"+body), 0o640)
			err := run(ctx, []string{"check", "--env-file", bad}, strings.NewReader(""), &bytes.Buffer{}, serve)
			if err == nil || !strings.Contains(err.Error(), "line 2 is not KEY=VALUE") || strings.Contains(err.Error(), "0123456789abcdef") {
				t.Fatalf("err = %v", err)
			}
		})
	}
	if err := run(ctx, []string{"check", "--env-file", filepath.Join(dir, "none.env")}, strings.NewReader(""), &bytes.Buffer{}, serve); err == nil {
		t.Fatal("a missing env file passed")
	}
	if err := run(ctx, []string{"check", "--env-file"}, strings.NewReader(""), &bytes.Buffer{}, serve); err == nil {
		t.Fatal("--env-file with no file passed")
	}
}
