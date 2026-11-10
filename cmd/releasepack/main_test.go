package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/VBCDX/dispatch/internal/release"
	"golang.org/x/crypto/blake2b"
)

// A minimal static ELF is not needed here: pack's own checks are tested in
// internal/release. These tests cover the command's arguments, its stdin
// contract and its exit codes, on a tree packed by the package itself.

func code(err error) int {
	var e *release.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return -1
}

func TestUsageErrorsExitTwo(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"bogus"},
		{"pack", "1.0.0", "dist"},
		{"sign", "checksums.json"},
		{"sign", "--key", "k", "checksums.json"},
		{"contract-sign", "checksums.json"},
		{"contract-sign", "--out", "k", "checksums.json"},
	} {
		if err := run(args, strings.NewReader(""), &bytes.Buffer{}); code(err) != release.ExitUsage {
			t.Errorf("%v: err = %v, want exit %d", args, err, release.ExitUsage)
		}
	}
}

// keyFile is an unencrypted minisign secret key file for k (checksummed).
func keyFile(k release.SecretKey) string {
	raw := make([]byte, 158)
	copy(raw, "Ed")
	copy(raw[4:], "B2")
	copy(raw[54:], k.ID[:])
	copy(raw[62:], k.Key)
	h, _ := blake2b.New256(nil)
	h.Write(raw[:2])
	h.Write(raw[54:126])
	copy(raw[126:], h.Sum(nil))
	return "untrusted comment: minisign secret key\n" + base64.StdEncoding.EncodeToString(raw) + "\n"
}

// tree writes a checksums.json pair whose one listed file exists, like a packed root.
func tree(t *testing.T) (dir string, copies []string) {
	t.Helper()
	dir = t.TempDir()
	bin := filepath.Join(dir, "@vbcdx/dispatch-linux-x64-gnu/bin/dispatch")
	os.MkdirAll(filepath.Dir(bin), 0o755)
	os.WriteFile(bin, []byte("binary"), 0o755)
	// sha256("binary")
	doc := `{"schema":1,"package":"@vbcdx/dispatch","version":"0.3.0","files":{"@vbcdx/dispatch-linux-x64-gnu/bin/dispatch":"9a3a45d01531a20e89ac6ae10b0b0beb0492acd7216a368aa062d1a5fecaf9cd"}}`
	copies = []string{filepath.Join(dir, "checksums.json"), filepath.Join(dir, "@vbcdx/dispatch/checksums.json")}
	for _, c := range copies {
		os.MkdirAll(filepath.Dir(c), 0o755)
		os.WriteFile(c, []byte(doc), 0o644)
	}
	return dir, copies
}

func TestSignTakesTheKeyOnStdinAndContractSignWritesItsPublicKey(t *testing.T) {
	dir, copies := tree(t)
	k, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	pub := filepath.Join(dir, "minisign.pub")
	os.WriteFile(pub, []byte("untrusted comment: minisign public key\n"+k.Public().String()+"\n"), 0o644)
	var out bytes.Buffer
	args := append([]string{"sign", "--public-key", pub}, copies...)
	if err := run(args, strings.NewReader("\n"+keyFile(k)), &out); err != nil {
		t.Fatal(err)
	}
	secretLine := strings.Split(keyFile(k), "\n")[1]
	if !strings.Contains(out.String(), "vbcdx-release @vbcdx/dispatch 0.3.0") || strings.Contains(out.String(), secretLine[:24]) {
		t.Fatalf("output %q", out.String())
	}
	for _, c := range copies {
		if _, err := os.Stat(c + ".minisig"); err != nil {
			t.Fatal(err)
		}
	}
	// Another key than the pinned one: exit 5, and the key is never echoed.
	other, _ := release.GenerateKey()
	err = run(args, strings.NewReader("\n"+keyFile(other)), &out)
	if code(err) != release.ExitInvalid || strings.Contains(err.Error(), strings.Split(keyFile(other), "\n")[1][:24]) {
		t.Fatalf("other key: err = %v", err)
	}
	// No pinned key file: exit 4.
	if err := run(append([]string{"sign", "--public-key", filepath.Join(dir, "none")}, copies...), strings.NewReader("\n"+keyFile(k)), &out); code(err) != release.ExitIO {
		t.Fatalf("missing pinned key: err = %v", err)
	}
	// contract-sign writes the throwaway key's line, which parses.
	keyOut := filepath.Join(dir, "contract.pub")
	if err := run(append([]string{"contract-sign", "--public-key-out", keyOut}, copies...), nil, &out); err != nil {
		t.Fatal(err)
	}
	line, _ := os.ReadFile(keyOut)
	if _, err := release.ParsePublicKey(string(line)); err != nil {
		t.Fatalf("contract key %q: %v", line, err)
	}
}
