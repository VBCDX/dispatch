// Package vbcdx is Dispatch's end of the VBCDX control plane: the check of the Vbcdx-Assertion vbcdx-control
// attaches to every op it forwards, and the client that fetches the control
// plane's signing keys.
//
// [Verifier] is a port of vbcdx-control's Rust Verifier
// (crates/vbcdx-control/src/assertion.rs) and must agree with it: the tests
// run it against vectors signed by the Rust KeySet (testdata/vectors.json).
package vbcdx

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
)

// The assertion's fixed values (assertion.rs).
const (
	Issuer = "vbcdx-control"
	Typ    = "vbcdx-assertion+jwt"
	// TTL is an assertion's longest lifetime, in seconds.
	TTL = 60
	// Skew is the clock skew allowed on iat and exp, in seconds.
	Skew = 5
	// MinRefresh is the least time between two key refreshes for an
	// unknown kid, so junk kids can't become a refresh storm.
	MinRefresh = 30
	// MaxKeyAge is how long a fetched key set is trusted before an assertion
	// refreshes it. A refresh runs only when an assertion arrives (routine,
	// once the set is this old) or when it names an unknown kid: there is no
	// background fetcher.
	//
	// So a key the control plane removes is dropped at the next successful
	// refresh, not at the removal. With steady traffic that is at most
	// MaxKeyAge after the last fetch before the removal, plus TTL + 2*Skew
	// for an assertion it signed while it was current. On a service that
	// receives no traffic the key keeps working until the first request that
	// follows, however late, and that request can itself be signed by the
	// removed key. A restart drops it at once (the start-up fetch); the age
	// is a build-time constant, not a setting.
	MaxKeyAge = 5 * 60
)

// Scope is an org or workspace claim: its id and the caller's role, which is
// nil in a workspace the caller isn't a member of.
type Scope struct {
	ID   string  `json:"id"`
	Role *string `json:"role"`
}

// Claims is who a forwarded request is from.
type Claims struct {
	// Sub is usr_… (ag_… once agent tokens exist).
	Sub  string `json:"sub"`
	Kind string `json:"kind"`
	Org  *Scope `json:"org,omitempty"`
	Ws   *Scope `json:"ws,omitempty"`
	// Sidecar is the enrolled sidecar the request came through.
	Sidecar string `json:"sidecar,omitempty"`
	// Session is the sha256 of the caller's session token, never the token.
	Session string `json:"session,omitempty"`
	// LocalPeer is the uid the sidecar attests: audit metadata, never
	// authority.
	LocalPeer *uint32 `json:"local_peer,omitempty"`
}

// Refused is why an assertion was refused. Each is a 401 to the caller; the
// value is for the log.
type Refused string

const (
	Malformed       Refused = "malformed"
	Algorithm       Refused = "algorithm"
	UnknownKey      Refused = "unknown_key"
	Signature       Refused = "signature"
	Audience        Refused = "audience"
	Lifetime        Refused = "lifetime"
	Replayed        Refused = "replayed"
	KeysUnavailable Refused = "keys_unavailable"
)

func (r Refused) Error() string { return "assertion refused: " + string(r) }

// RefreshFunc fetches a fresh JWK Set (GET /control/v1/keys).
type RefreshFunc func(ctx context.Context) ([]byte, error)

// Verifier checks assertions for one audience. One per service, shared by
// its handlers.
//
// An assertion is valid from iat-Skew to exp+Skew, at most TTL+2×Skew (70 s)
// of wall time. A jti is remembered for that window and then pruned; a reused
// jti after it is refused as Lifetime, never accepted.
type Verifier struct {
	aud string

	mu      sync.Mutex
	current map[string]ed25519.PublicKey
	retired map[string]retiredKey

	startedAt      *int64 // when the set handed to NewVerifier was fetched; ages it until a refresh succeeds
	lastRefresh    *int64 // when a routine refresh was last attempted, or a fetch last succeeded
	lastKidAttempt *int64 // when an unknown-kid fetch was last attempted, or a fetch last succeeded; paces that path alone

	seenMu   sync.Mutex
	jtis     map[string]int64
	prunedAt int64
}

type retiredKey struct {
	pub   ed25519.PublicKey
	until int64
}

var b64 = base64.RawURLEncoding

// ParseJWKS returns a JWK Set's Ed25519 public keys by kid. Other entries are
// skipped.
func ParseJWKS(jwks []byte) map[string]ed25519.PublicKey {
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Crv string `json:"crv"`
			Kid string `json:"kid"`
			X   string `json:"x"`
		} `json:"keys"`
	}
	out := map[string]ed25519.PublicKey{}
	if json.Unmarshal(jwks, &set) != nil {
		return out
	}
	for _, k := range set.Keys {
		if k.Kty != "OKP" || k.Crv != "Ed25519" || k.Kid == "" {
			continue
		}
		pk, err := b64.DecodeString(k.X)
		if err != nil || len(pk) != ed25519.PublicKeySize {
			continue
		}
		out[k.Kid] = ed25519.PublicKey(pk)
	}
	return out
}

// NewVerifier is a verifier for audience aud, starting from jwks, which was
// fetched at fetchedAt (Unix seconds). jwks may be empty (a start-up fetch
// that failed), and the first assertion then refreshes.
func NewVerifier(aud string, jwks []byte, fetchedAt int64) *Verifier {
	return &Verifier{
		aud:       aud,
		current:   ParseJWKS(jwks),
		retired:   map[string]retiredKey{},
		startedAt: &fetchedAt,
		jtis:      map[string]int64{},
	}
}

// Remembered is how many jtis are held (for tests and metrics).
func (v *Verifier) Remembered() int {
	v.seenMu.Lock()
	defer v.seenMu.Unlock()
	return len(v.jtis)
}

func (v *Verifier) key(kid string, now int64) (ed25519.PublicKey, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if pk, ok := v.current[kid]; ok {
		return pk, true
	}
	if r, ok := v.retired[kid]; ok && now <= r.until {
		return r.pub, true
	}
	return nil, false
}

// mayRefresh reports whether an unknown kid may refresh now, and if so
// records the attempt. Its window is its own: a routine refresh, or a
// failed one, never closes it.
func (v *Verifier) mayRefresh(now int64) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.lastKidAttempt != nil {
		d := now - *v.lastKidAttempt
		if d < 0 {
			d = -d
		}
		if d < MinRefresh {
			return false
		}
	}
	t := now
	v.lastKidAttempt = &t
	return true
}

// dueForRefresh reports whether a routine key-set refresh is due, marking
// the attempt so concurrent verifies don't all fetch. The age is measured
// from the last successful fetch, the last routine attempt (so a failed one
// is not retried on every request), or the start-up fetch.
func (v *Verifier) dueForRefresh(now int64) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	base := *v.startedAt
	if v.lastRefresh != nil {
		base = *v.lastRefresh
	}
	d := now - base
	if d < 0 {
		d = -d
	}
	if d < MaxKeyAge {
		return false
	}
	t := now
	v.lastRefresh = &t
	return true
}

// install puts a fetched JWK Set in place. An empty or unparseable one is
// refused and the old keys stay: never an empty key set. Dropped keys are
// kept until any assertion they signed has expired.
func (v *Verifier) install(jwks []byte, now int64) bool {
	fresh := ParseJWKS(jwks)
	if len(fresh) == 0 {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	old := v.current
	v.current = fresh
	until := now + TTL + 2*Skew
	for kid, pk := range old {
		if _, still := fresh[kid]; !still {
			v.retired[kid] = retiredKey{pub: pk, until: until}
		}
	}
	for kid, r := range v.retired {
		if now > r.until {
			delete(v.retired, kid)
		}
	}
	// A fetched set answers every kid question, so it starts both windows.
	t := now
	v.lastRefresh = &t
	v.lastKidAttempt = &t
	return true
}

// Verify checks jws at time now (Unix seconds). On an unknown kid it calls
// refresh once for a fresh JWK Set, then refuses if the kid is still
// unknown. An accepted jti is refused if seen again.
func (v *Verifier) Verify(ctx context.Context, jws string, now int64, refresh RefreshFunc) (Claims, error) {
	parts := strings.Split(jws, ".")
	if len(parts) != 3 {
		return Claims{}, Malformed
	}
	h, p, s := parts[0], parts[1], parts[2]
	var header struct {
		Alg string  `json:"alg"`
		Typ string  `json:"typ"`
		Kid *string `json:"kid"`
	}
	if !decodeJSON(h, &header) {
		return Claims{}, Malformed
	}
	if header.Alg != "EdDSA" || header.Typ != Typ {
		return Claims{}, Algorithm
	}
	if header.Kid == nil {
		return Claims{}, Malformed
	}
	sig, err := b64.DecodeString(s)
	if err != nil {
		return Claims{}, Malformed
	}
	// The cheap refusals come before any key lookup, so a junk assertion
	// never costs a refresh. They read the same payload bytes the signature
	// check below covers, so nothing unsigned is trusted.
	var payload struct {
		Iss *string `json:"iss"`
		Aud *string `json:"aud"`
		Iat *int64  `json:"iat"`
		Exp *int64  `json:"exp"`
		Jti *string `json:"jti"`
	}
	if !decodeJSON(p, &payload) {
		return Claims{}, Malformed
	}
	if payload.Iss == nil || *payload.Iss != Issuer {
		return Claims{}, Malformed
	}
	if payload.Aud == nil || *payload.Aud != v.aud {
		return Claims{}, Audience
	}
	if payload.Iat == nil || payload.Exp == nil {
		return Claims{}, Malformed
	}
	iat, exp := *payload.Iat, *payload.Exp
	if exp-iat > TTL || iat > now+Skew || exp+Skew <= now {
		return Claims{}, Lifetime
	}
	if payload.Jti == nil {
		return Claims{}, Malformed
	}
	jti := *payload.Jti
	// A routine refresh before the key lookup drops keys the control plane
	// removed even when the assertion names a kid still in the old set. A
	// failed fetch leaves the current keys untouched. It runs inline, so one
	// request per MaxKeyAge pays for the fetch; that is the accepted cost of
	// not running a background fetcher in every service.
	if v.dueForRefresh(now) {
		if fresh, err := refresh(ctx); err == nil {
			v.install(fresh, now)
		}
	}
	pk, ok := v.key(*header.Kid, now)
	if !ok {
		if !v.mayRefresh(now) {
			return Claims{}, UnknownKey
		}
		fresh, err := refresh(ctx)
		if err != nil || !v.install(fresh, now) {
			return Claims{}, KeysUnavailable
		}
		if pk, ok = v.key(*header.Kid, now); !ok {
			return Claims{}, UnknownKey
		}
	}
	if !ed25519.Verify(pk, []byte(h+"."+p), sig) {
		return Claims{}, Signature
	}
	v.seenMu.Lock()
	// Pruned at most once a second, not on every request.
	if now != v.prunedAt {
		for j, e := range v.jtis {
			if e+Skew <= now {
				delete(v.jtis, j)
			}
		}
		v.prunedAt = now
	}
	if _, seen := v.jtis[jti]; seen {
		v.seenMu.Unlock()
		return Claims{}, Replayed
	}
	v.jtis[jti] = exp
	v.seenMu.Unlock()
	var c Claims
	if !decodeJSON(p, &c) || c.Sub == "" || c.Kind == "" {
		return Claims{}, Malformed
	}
	return c, nil
}

// decodeJSON decodes one base64url JWS part into v.
func decodeJSON(part string, v any) bool {
	raw, err := b64.DecodeString(part)
	if err != nil {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	return d.Decode(v) == nil
}

// IsRefused reports whether err is a Refused.
func IsRefused(err error) bool {
	var r Refused
	return errors.As(err, &r)
}
