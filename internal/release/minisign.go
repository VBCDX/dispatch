package release

// Minisign, the signature format the service installer verifies
// (https://jedisct1.github.io/minisign/; the installer's src/service/minisign.js):
//
//	public key  base64( "Ed" | key id (8) | Ed25519 public key (32) )
//	secret key  base64( "Ed" | kdf "\0\0" | "B2" | salt (32) | opslimit (8) | memlimit (8)
//	                    | key id (8) | Ed25519 secret key (64) | checksum (32) )
//	signature   "untrusted comment: …"
//	            base64( "ED" | key id (8) | Ed25519 signature over BLAKE2b-512(file) )
//	            "trusted comment: <text>"
//	            base64( Ed25519 signature over ( signature (64) | <text> ) )
//
// Only what a CI signer needs: an unencrypted secret key (the DEV release key is
// passwordless), prehashed "ED" signatures, and a throwaway key for the
// contract test. The secret key's text never appears in an error.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/blake2b"
)

const (
	publicKeyLen = 2 + 8 + ed25519.PublicKeySize
	secretKeyLen = 2 + 2 + 2 + 32 + 8 + 8 + 8 + ed25519.PrivateKeySize + 32
	// The byte ranges of a secret key's fields.
	skKeyID = 54
	skKey   = 62
	skChk   = 126
)

// PublicKey is a minisign Ed25519 public key.
type PublicKey struct {
	ID  [8]byte
	Key ed25519.PublicKey
}

// String is the key's base64 line, the form the installer pins.
func (p PublicKey) String() string {
	raw := append(append([]byte("Ed"), p.ID[:]...), p.Key...)
	return base64.StdEncoding.EncodeToString(raw)
}

// SecretKey is a minisign Ed25519 secret key.
type SecretKey struct {
	ID  [8]byte
	Key ed25519.PrivateKey
}

// Public is the key's public half.
func (s SecretKey) Public() PublicKey {
	return PublicKey{ID: s.ID, Key: s.Key.Public().(ed25519.PublicKey)}
}

// Wipe zeroes the key's bytes.
func (s *SecretKey) Wipe() {
	for i := range s.Key {
		s.Key[i] = 0
	}
}

// ParsePublicKey reads the bare base64 line or a .pub file's two lines.
func ParsePublicKey(text string) (PublicKey, error) {
	var line string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "untrusted comment:") {
			line = l
		}
	}
	raw, err := base64.StdEncoding.DecodeString(line)
	if err != nil || len(raw) != publicKeyLen || string(raw[:2]) != "Ed" {
		return PublicKey{}, errors.New("not a minisign Ed25519 public key")
	}
	var p PublicKey
	copy(p.ID[:], raw[2:10])
	p.Key = ed25519.PublicKey(bytes.Clone(raw[10:]))
	return p, nil
}

// errSecretKey is the one error a bad secret key gets: it never says more,
// so nothing from the key reaches a log.
var errSecretKey = errors.New("the release secret key could not be read (an unencrypted minisign key is required)")

// ParseSecretKey reads an unencrypted minisign secret key file. Its checksum
// must be BLAKE2b-256("Ed" | key id | key), or all zero as the reference
// `minisign -G -W` writes it; either way the key must be self-consistent (its
// public half is the one its seed derives).
// It reads text in place and makes no string copy of it, so the caller can
// wipe its buffer afterwards.
func ParseSecretKey(text []byte) (SecretKey, error) {
	first, rest, _ := bytes.Cut(text, []byte("\n"))
	second, _, _ := bytes.Cut(rest, []byte("\n"))
	second = bytes.TrimSpace(second)
	if !bytes.HasPrefix(first, []byte("untrusted comment:")) || len(second) == 0 {
		return SecretKey{}, errSecretKey
	}
	raw := make([]byte, base64.StdEncoding.DecodedLen(len(second)))
	defer wipe(raw)
	n, err := base64.StdEncoding.Decode(raw, second)
	raw = raw[:n]
	if err != nil || len(raw) != secretKeyLen || string(raw[:2]) != "Ed" || string(raw[4:6]) != "B2" {
		return SecretKey{}, errSecretKey
	}
	if raw[2] != 0 || raw[3] != 0 {
		return SecretKey{}, errors.New("the release secret key is password-protected; the CI signer takes an unencrypted key only")
	}
	chk := raw[skChk:]
	if !allZero(chk) {
		h, _ := blake2b.New256(nil)
		h.Write(raw[:2])
		h.Write(raw[skKeyID:skChk])
		if subtle.ConstantTimeCompare(h.Sum(nil), chk) != 1 {
			return SecretKey{}, errSecretKey
		}
	}
	key := ed25519.PrivateKey(bytes.Clone(raw[skKey:skChk]))
	derived := ed25519.NewKeyFromSeed(key.Seed())
	defer wipe(derived)
	if subtle.ConstantTimeCompare(derived, key) != 1 {
		wipe(key)
		return SecretKey{}, errSecretKey
	}
	var s SecretKey
	copy(s.ID[:], raw[skKeyID:skKey])
	s.Key = key
	return s, nil
}

// GenerateKey makes a throwaway key, for the contract test only.
func GenerateKey() (SecretKey, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return SecretKey{}, err
	}
	var s SecretKey
	if _, err := rand.Read(s.ID[:]); err != nil {
		return SecretKey{}, err
	}
	s.Key = key
	return s, nil
}

// Sign makes a prehashed minisign signature of data.
func Sign(key SecretKey, data []byte, untrusted, trusted string) (string, error) {
	if strings.ContainsAny(untrusted+trusted, "\r\n") {
		return "", errors.New("a minisign comment is one line")
	}
	hash := blake2b.Sum512(data)
	sig := ed25519.Sign(key.Key, hash[:])
	global := ed25519.Sign(key.Key, append(bytes.Clone(sig), trusted...))
	line := append(append([]byte("ED"), key.ID[:]...), sig...)
	return fmt.Sprintf("untrusted comment: %s\n%s\ntrusted comment: %s\n%s\n",
		untrusted, base64.StdEncoding.EncodeToString(line), trusted,
		base64.StdEncoding.EncodeToString(global)), nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
