package vbcdx

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// vectors are signed by vbcdx-control's Rust KeySet (made once with
// KeySet::load_or_init and KeySet::issue at now = 1_800_000_000).
type vectors struct {
	Now        int64           `json:"now"`
	JWKS       json.RawMessage `json:"jwks"`
	OK         string          `json:"ok"`
	Nonmember  string          `json:"nonmember"`
	KeyholeAud string          `json:"keyhole_aud"`
	Expired    string          `json:"expired"`
	Future     string          `json:"future"`
	Claims     Claims          `json:"claims"`
}

func loadVectors(t *testing.T) vectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func noRefresh(t *testing.T) RefreshFunc {
	return func(context.Context) ([]byte, error) {
		t.Helper()
		t.Fatal("refresh called")
		return nil, nil
	}
}

func TestRustVectorsVerify(t *testing.T) {
	v := loadVectors(t)
	ctx := context.Background()
	ver := NewVerifier("dispatch", v.JWKS)
	c, err := ver.Verify(ctx, v.OK, v.Now, noRefresh(t))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(c)
	want, _ := json.Marshal(v.Claims)
	if string(got) != string(want) {
		t.Fatalf("claims\n got %s\nwant %s", got, want)
	}
	if c.Ws == nil || c.Ws.Role == nil || *c.Ws.Role != "member" || c.LocalPeer == nil || *c.LocalPeer != 1000 {
		t.Fatalf("claims %+v", c)
	}
	// Once only.
	if _, err := ver.Verify(ctx, v.OK, v.Now, noRefresh(t)); !errors.Is(err, Replayed) {
		t.Fatalf("replay: %v", err)
	}
	// A non-member's workspace role is null.
	c, err = ver.Verify(ctx, v.Nonmember, v.Now, noRefresh(t))
	if err != nil || c.Ws == nil || c.Ws.ID != "ws_vector" || c.Ws.Role != nil {
		t.Fatalf("nonmember: %+v %v", c, err)
	}
	for name, tc := range map[string]struct {
		jws  string
		now  int64
		want Refused
	}{
		"another audience":         {v.KeyholeAud, v.Now, Audience},
		"expired":                  {v.Expired, v.Now, Lifetime},
		"not yet valid":            {v.Future, v.Now, Lifetime},
		"just past exp + skew":     {v.OK, v.Now + TTL + Skew, Lifetime},
		"before iat - skew":        {v.OK, v.Now - Skew - 1, Lifetime},
		"signature bit flipped":    {flipLast(v.OK), v.Now, Signature},
		"payload swapped":          {swapPayload(v.OK, v.Nonmember), v.Now, Signature},
		"two parts":                {"a.b", v.Now, Malformed},
		"four parts":               {v.OK + ".x", v.Now, Malformed},
		"not base64 in the header": {"!!!." + strings.SplitN(v.OK, ".", 2)[1], v.Now, Malformed},
	} {
		if _, err := NewVerifier("dispatch", v.JWKS).Verify(ctx, tc.jws, tc.now, noRefresh(t)); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %s", name, err, tc.want)
		}
	}
	// Inside the skew it still verifies.
	if _, err := NewVerifier("dispatch", v.JWKS).Verify(ctx, v.OK, v.Now+TTL+Skew-1, noRefresh(t)); err != nil {
		t.Fatalf("within skew: %v", err)
	}
	if _, err := NewVerifier("dispatch", v.JWKS).Verify(ctx, v.OK, v.Now-Skew, noRefresh(t)); err != nil {
		t.Fatalf("iat - skew: %v", err)
	}
}

func flipLast(jws string) string {
	parts := strings.Split(jws, ".")
	sig, _ := b64.DecodeString(parts[2])
	sig[len(sig)-1] ^= 1
	parts[2] = b64.EncodeToString(sig)
	return strings.Join(parts, ".")
}

func swapPayload(a, b string) string {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	return pa[0] + "." + pb[1] + "." + pa[2]
}

// signer makes assertions with a test key, for the cases the Rust signer
// never makes (a wrong iss, alg or typ, a long lifetime, missing fields).
type signer struct {
	kid  string
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
}

func newSigner(t *testing.T, kid string) signer {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signer{kid: kid, priv: priv, pub: pub}
}

func (s signer) jwks(others ...signer) []byte {
	keys := []map[string]string{}
	for _, k := range append([]signer{s}, others...) {
		keys = append(keys, map[string]string{"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "kid": k.kid, "x": b64.EncodeToString(k.pub)})
	}
	b, _ := json.Marshal(map[string]any{"keys": keys})
	return b
}

func (s signer) sign(header, payload map[string]any) string {
	h, _ := json.Marshal(header)
	p, _ := json.Marshal(payload)
	in := b64.EncodeToString(h) + "." + b64.EncodeToString(p)
	return in + "." + b64.EncodeToString(ed25519.Sign(s.priv, []byte(in)))
}

func (s signer) assertion(now int64, jti string, edit func(h, p map[string]any)) string {
	h := map[string]any{"alg": "EdDSA", "typ": Typ, "kid": s.kid}
	p := map[string]any{"iss": Issuer, "aud": "dispatch", "iat": now, "exp": now + TTL, "jti": jti, "sub": "usr_a", "kind": "user"}
	if edit != nil {
		edit(h, p)
	}
	return s.sign(h, p)
}

func TestRefusalsTheRustSignerNeverMakes(t *testing.T) {
	ctx := context.Background()
	const now = 1_800_000_000
	s := newSigner(t, "k1")
	for name, tc := range map[string]struct {
		edit func(h, p map[string]any)
		want Refused
	}{
		"alg none":         {func(h, _ map[string]any) { h["alg"] = "none" }, Algorithm},
		"alg HS256":        {func(h, _ map[string]any) { h["alg"] = "HS256" }, Algorithm},
		"another typ":      {func(h, _ map[string]any) { h["typ"] = "JWT" }, Algorithm},
		"no typ":           {func(h, _ map[string]any) { delete(h, "typ") }, Algorithm},
		"no kid":           {func(h, _ map[string]any) { delete(h, "kid") }, Malformed},
		"another issuer":   {func(_, p map[string]any) { p["iss"] = "evil" }, Malformed},
		"no issuer":        {func(_, p map[string]any) { delete(p, "iss") }, Malformed},
		"no audience":      {func(_, p map[string]any) { delete(p, "aud") }, Audience},
		"an audience list": {func(_, p map[string]any) { p["aud"] = []string{"dispatch"} }, Malformed},
		"lives 61 s":       {func(_, p map[string]any) { p["exp"] = now + TTL + 1 }, Lifetime},
		"no exp":           {func(_, p map[string]any) { delete(p, "exp") }, Malformed},
		"a float iat":      {func(_, p map[string]any) { p["iat"] = 1.5 }, Malformed},
		"no jti":           {func(_, p map[string]any) { delete(p, "jti") }, Malformed},
		"no sub":           {func(_, p map[string]any) { delete(p, "sub") }, Malformed},
		"no kind":          {func(_, p map[string]any) { delete(p, "kind") }, Malformed},
	} {
		jws := s.assertion(now, "j-"+name, tc.edit)
		if _, err := NewVerifier("dispatch", s.jwks()).Verify(ctx, jws, now, noRefresh(t)); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %s", name, err, tc.want)
		}
	}
	// A junk assertion refused by the cheap checks never costs a refresh,
	// even with an unknown kid.
	jws := s.assertion(now, "j", func(h, p map[string]any) { h["kid"] = "nope"; p["aud"] = "keyhole" })
	if _, err := NewVerifier("dispatch", nil).Verify(ctx, jws, now, noRefresh(t)); !errors.Is(err, Audience) {
		t.Fatal(err)
	}
}

func TestUnknownKidsRefreshAtMostEvery30s(t *testing.T) {
	ctx := context.Background()
	const now = 1_800_000_000
	s1, s2, s3 := newSigner(t, "k1"), newSigner(t, "k2"), newSigner(t, "k3")
	calls := 0
	serve := s1.jwks(s2)
	refresh := func(context.Context) ([]byte, error) { calls++; return serve, nil }
	v := NewVerifier("dispatch", nil)
	// Starts empty: the first assertion refreshes and verifies.
	if _, err := v.Verify(ctx, s1.assertion(now, "a", nil), now, refresh); err != nil || calls != 1 {
		t.Fatalf("%v calls=%d", err, calls)
	}
	if _, err := v.Verify(ctx, s2.assertion(now, "b", nil), now, refresh); err != nil || calls != 1 {
		t.Fatalf("k2 is in the set: %v calls=%d", err, calls)
	}
	// k3 is unknown and the last refresh was under 30 s ago: refused, no call.
	if _, err := v.Verify(ctx, s3.assertion(now+29, "c", nil), now+29, refresh); !errors.Is(err, UnknownKey) || calls != 1 {
		t.Fatalf("%v calls=%d", err, calls)
	}
	// At 30 s it may refresh; still unknown in the new set: refused.
	if _, err := v.Verify(ctx, s3.assertion(now+30, "d", nil), now+30, refresh); !errors.Is(err, UnknownKey) || calls != 2 {
		t.Fatalf("%v calls=%d", err, calls)
	}
	// A clock that went a little backwards doesn't reopen the window…
	if _, err := v.Verify(ctx, s3.assertion(now+1, "e", nil), now+1, refresh); !errors.Is(err, UnknownKey) || calls != 2 {
		t.Fatalf("%v calls=%d", err, calls)
	}
	// …but one set back by more than the window isn't stuck without keys
	// until it catches up.
	back := int64(now + 30 - MinRefresh - 1)
	if _, err := v.Verify(ctx, s3.assertion(back, "e2", nil), back, refresh); !errors.Is(err, UnknownKey) || calls != 3 {
		t.Fatalf("a clock set back: %v calls=%d", err, calls)
	}
	// Rotation: the set now holds k3 only. k1 stays valid for its last
	// assertions' lifetime, then is dropped.
	serve = s3.jwks()
	if _, err := v.Verify(ctx, s3.assertion(now+60, "f", nil), now+60, refresh); err != nil || calls != 4 {
		t.Fatalf("%v calls=%d", err, calls)
	}
	if _, err := v.Verify(ctx, s1.assertion(now+60, "g", nil), now+60, noRefresh(t)); err != nil {
		t.Fatalf("a retired key within its window: %v", err)
	}
	until := int64(now + 60 + TTL + 2*Skew)
	if _, err := v.Verify(ctx, s1.assertion(until, "h", nil), until, noRefresh(t)); err != nil {
		t.Fatalf("at the end of the window: %v", err)
	}
	later := until + 1
	if _, err := v.Verify(ctx, s1.assertion(later, "i", nil), later, refresh); !errors.Is(err, UnknownKey) {
		t.Fatalf("past the window: %v", err)
	}
}

func TestABadRefreshKeepsTheKeys(t *testing.T) {
	ctx := context.Background()
	const now = 1_800_000_000
	s1, s2 := newSigner(t, "k1"), newSigner(t, "k2")
	v := NewVerifier("dispatch", s1.jwks())
	for i, resp := range []func() ([]byte, error){
		func() ([]byte, error) { return []byte(`{"keys":[]}`), nil },
		func() ([]byte, error) { return []byte(`garbage`), nil },
		func() ([]byte, error) { return []byte(`{"keys":[{"kty":"RSA","kid":"k2","n":"x"}]}`), nil },
		func() ([]byte, error) { return nil, fmt.Errorf("down") },
	} {
		at := now + int64(i)*MinRefresh
		r := resp
		if _, err := v.Verify(ctx, s2.assertion(at, fmt.Sprint("x", i), nil), at, func(context.Context) ([]byte, error) { return r() }); !errors.Is(err, KeysUnavailable) {
			t.Fatalf("%d: %v", i, err)
		}
		// k1 still verifies: the bad set was never installed.
		if _, err := v.Verify(ctx, s1.assertion(at, fmt.Sprint("y", i), nil), at, noRefresh(t)); err != nil {
			t.Fatalf("%d: k1 lost: %v", i, err)
		}
	}
}

func TestJtisArePrunedAfterTheirWindow(t *testing.T) {
	ctx := context.Background()
	const now = 1_800_000_000
	s := newSigner(t, "k1")
	v := NewVerifier("dispatch", s.jwks())
	for i := range 5 {
		if _, err := v.Verify(ctx, s.assertion(now, fmt.Sprint(i), nil), now, noRefresh(t)); err != nil {
			t.Fatal(err)
		}
	}
	if v.Remembered() != 5 {
		t.Fatal(v.Remembered())
	}
	// Still inside exp + skew: kept, and a replay is refused.
	in := int64(now + TTL + Skew - 1)
	if _, err := v.Verify(ctx, s.assertion(now, "0", nil), in, noRefresh(t)); !errors.Is(err, Replayed) {
		t.Fatal(err)
	}
	if _, err := v.Verify(ctx, s.assertion(in, "new", nil), in, noRefresh(t)); err != nil {
		t.Fatal(err)
	}
	if v.Remembered() != 6 {
		t.Fatal(v.Remembered())
	}
	// Past it: the first five are gone; the newer one stays.
	past := int64(now + TTL + Skew)
	if _, err := v.Verify(ctx, s.assertion(past, "newer", nil), past, noRefresh(t)); err != nil {
		t.Fatal(err)
	}
	if v.Remembered() != 2 {
		t.Fatalf("remembered %d, want 2", v.Remembered())
	}
}

// r2 B1: only well-formed Ed25519 keys are installed. A short x matters:
// ed25519.Verify panics on a key that isn't 32 bytes, so a key set carrying
// one must never let it reach Verify.
func TestParseJWKSKeepsOnlyWellFormedEd25519Keys(t *testing.T) {
	good := newSigner(t, "good")
	x := b64.EncodeToString(good.pub)
	short := b64.EncodeToString(good.pub[:16])
	long := b64.EncodeToString(append(append([]byte{}, good.pub...), 0))
	set := fmt.Sprintf(`{"keys":[
		{"kty":"OKP","crv":"Ed25519","kid":"good","x":%q},
		{"kty":"OKP","crv":"Ed25519","kid":"short","x":%q},
		{"kty":"OKP","crv":"Ed25519","kid":"long","x":%q},
		{"kty":"OKP","crv":"X25519","kid":"crv","x":%q},
		{"kty":"EC","crv":"Ed25519","kid":"kty","x":%q},
		{"kty":"OKP","crv":"Ed25519","kid":"","x":%q},
		{"kty":"OKP","crv":"Ed25519","kid":"b64","x":"!!not base64!!"}
	]}`, x, short, long, x, x, x)
	got := ParseJWKS([]byte(set))
	if len(got) != 1 || !got["good"].Equal(good.pub) {
		t.Fatalf("installed %v", got)
	}
	if len(ParseJWKS([]byte(`nope`))) != 0 || len(ParseJWKS(nil)) != 0 {
		t.Fatal("garbage parsed")
	}
	// An assertion naming a dropped kid is refused as unknown, without a
	// panic, even when it is signed with a matching key.
	ctx := context.Background()
	const now = 1_800_000_000
	v := NewVerifier("dispatch", []byte(set))
	for _, kid := range []string{"short", "long", "crv", "kty", "b64"} {
		s := signer{kid: kid, priv: good.priv, pub: good.pub}
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("%s: panicked: %v", kid, p)
				}
			}()
			at := now + int64(len(kid))*MinRefresh
			_, err := v.Verify(ctx, s.assertion(at, "j-"+kid, nil), at, func(context.Context) ([]byte, error) { return []byte(set), nil })
			if !errors.Is(err, UnknownKey) {
				t.Fatalf("%s: %v", kid, err)
			}
		}()
	}
}
