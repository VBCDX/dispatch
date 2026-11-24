package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"testing"

	"github.com/VBCDX/dispatch/internal/vbcdx"
)

// NewKeyAndCSR's calls cannot fail with crypto/rand.Reader (their error
// branches were removed), so the row proves the output is still a key and a
// CSR that match each other and verify.
func TestR2PartBNewKeyAndCSRIsAKeyTheControlPlaneCanSign(t *testing.T) {
	keyPEM, csrPEM := vbcdx.NewKeyAndCSR()

	kb, rest := pem.Decode(keyPEM)
	if kb == nil || len(bytes.TrimSpace(rest)) != 0 {
		t.Fatalf("the key is not one PEM block: %d trailing bytes", len(rest))
	}
	if kb.Type != "PRIVATE KEY" {
		t.Fatalf("key PEM type = %q, want PRIVATE KEY", kb.Type)
	}
	k, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if err != nil {
		t.Fatalf("ParsePKCS8PrivateKey: %v", err)
	}
	priv, ok := k.(ed25519.PrivateKey)
	if !ok {
		t.Fatalf("the key is %T, want ed25519.PrivateKey", k)
	}

	cb, rest := pem.Decode(csrPEM)
	if cb == nil || len(bytes.TrimSpace(rest)) != 0 {
		t.Fatalf("the CSR is not one PEM block: %d trailing bytes", len(rest))
	}
	if cb.Type != "CERTIFICATE REQUEST" {
		t.Fatalf("CSR PEM type = %q, want CERTIFICATE REQUEST", cb.Type)
	}
	csr, err := x509.ParseCertificateRequest(cb.Bytes)
	if err != nil {
		t.Fatalf("ParseCertificateRequest: %v", err)
	}
	if err := csr.CheckSignature(); err != nil {
		t.Fatalf("the CSR does not verify: %v", err)
	}
	got, ok := csr.PublicKey.(ed25519.PublicKey)
	if !ok {
		t.Fatalf("the CSR's key is %T, want ed25519.PublicKey", csr.PublicKey)
	}
	if !bytes.Equal(got, priv.Public().(ed25519.PublicKey)) {
		t.Fatal("the CSR is not for the key beside it")
	}
}
