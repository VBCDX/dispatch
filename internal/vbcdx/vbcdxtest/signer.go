// Package vbcdxtest makes control-plane assertions for tests, shaped as
// vbcdx-control's KeySet makes them (the vbcdx package's tests also check
// the real thing, against vectors signed by the Rust KeySet).
package vbcdxtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/VBCDX/dispatch/internal/vbcdx"
)

var b64 = base64.RawURLEncoding

// Signer is a test signing key and its kid.
type Signer struct {
	Kid  string
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
}

// NewSigner makes a fresh key.
func NewSigner(kid string) *Signer {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	return &Signer{Kid: kid, priv: priv, pub: pub}
}

// JWKS is a JWK Set holding this key, as GET /control/v1/keys's data.
func (s *Signer) JWKS() []byte {
	b, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig", "kid": s.Kid, "x": b64.EncodeToString(s.pub), "status": "current",
	}}})
	return b
}

// Assert signs claims for aud, valid from now for vbcdx.TTL, with jti.
func (s *Signer) Assert(aud string, c vbcdx.Claims, jti string, now time.Time) string {
	h, _ := json.Marshal(map[string]any{"alg": "EdDSA", "typ": vbcdx.Typ, "kid": s.Kid})
	cb, _ := json.Marshal(c)
	p := map[string]any{}
	_ = json.Unmarshal(cb, &p)
	p["iss"], p["aud"], p["iat"], p["exp"], p["jti"] = vbcdx.Issuer, aud, now.Unix(), now.Unix()+vbcdx.TTL, jti
	pb, _ := json.Marshal(p)
	in := b64.EncodeToString(h) + "." + b64.EncodeToString(pb)
	return in + "." + b64.EncodeToString(ed25519.Sign(s.priv, []byte(in)))
}

// Role is a pointer to r, for a Scope.
func Role(r string) *string { return &r }
