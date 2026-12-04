package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// writeNew syncs what it just wrote, and a sync that fails after a
// successful write is reported to the caller: `link csr` then removes the
// half-made key rather than trusting it. An ordinary file syncs fine, so the
// descriptor is injected: a pipe takes the write and refuses the fsync with
// EINVAL, which is the arm this pins.
func TestWriteNewReportsASyncError(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	orig := openFile
	openFile = func(string, int, os.FileMode) (*os.File, error) { return pw, nil }
	t.Cleanup(func() { openFile = orig })

	path := filepath.Join(t.TempDir(), "link.key")
	err = writeNew(path, []byte("key material"), 0o600)
	if !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("writeNew = %v, want the pipe's EINVAL from the sync", err)
	}
	// Closed before the error is returned, so a caller that removes the
	// half-made key is not racing an open handle.
	if err := pw.Close(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("the descriptor is still open after writeNew returned: Close = %v", err)
	}
	// The write itself succeeded: the bytes are in the descriptor and only
	// the sync failed.
	got, err := io.ReadAll(pr)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "key material" {
		t.Fatalf("the written bytes = %q", got)
	}
}
