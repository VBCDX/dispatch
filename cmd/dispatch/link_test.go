package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `dispatch link csr` makes the key here (0600), never prints it, and
// refuses to overwrite anything.
func TestLinkCSR(t *testing.T) {
	dir := t.TempDir()
	key, csr := filepath.Join(dir, "link.key"), filepath.Join(dir, "link.csr")
	var out bytes.Buffer
	if err := run(t.Context(), []string{"link", "csr", "--key-out", key, "--csr-out", csr}, nil, &out, nil); err != nil {
		t.Fatal(err)
	}
	ki, _ := os.Stat(key)
	ci, _ := os.Stat(csr)
	if ki.Mode().Perm() != 0o600 || ci.Mode().Perm() != 0o644 {
		t.Fatalf("modes %v %v", ki.Mode(), ci.Mode())
	}
	kb, _ := os.ReadFile(key)
	if strings.Contains(out.String(), string(kb)) || strings.Contains(out.String(), "PRIVATE") {
		t.Fatal("the key was printed")
	}
	b, _ := pem.Decode(kb)
	pk, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	cb, _ := os.ReadFile(csr)
	c, _ := pem.Decode(cb)
	req, err := x509.ParseCertificateRequest(c.Bytes)
	if err != nil || req.CheckSignature() != nil {
		t.Fatalf("csr: %v", err)
	}
	if !pk.(ed25519.PrivateKey).Public().(ed25519.PublicKey).Equal(req.PublicKey) {
		t.Fatal("the CSR is not for the key")
	}
	// Existing paths: refused, and nothing is changed.
	for _, args := range [][]string{
		{"link", "csr", "--key-out", key, "--csr-out", filepath.Join(dir, "new.csr")},
		{"link", "csr", "--key-out", filepath.Join(dir, "new.key"), "--csr-out", csr},
	} {
		if err := run(t.Context(), args, nil, &out, nil); err == nil || !strings.Contains(err.Error(), "exists") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if after, _ := os.ReadFile(key); !bytes.Equal(after, kb) {
		t.Fatal("the key changed")
	}
	if _, err := os.Stat(filepath.Join(dir, "new.key")); err == nil {
		t.Fatal("a key was made although its CSR path exists")
	}
	for _, args := range [][]string{
		{"link"}, {"link", "key"}, {"link", "csr", "--key-out", key},
		{"link", "csr", "--key-out", "a", "--csr-out", "a"}, {"link", "csr", "--key-out", "a", "--csr-out", "b", "extra"},
	} {
		if err := run(t.Context(), args, nil, &out, nil); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}
