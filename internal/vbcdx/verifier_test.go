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
// token is one signed assertion from the vectors. The file keeps it as its
// three base64url parts, joined here, so no line of the tree holds a whole
// signed token.
type token string

func (t *token) UnmarshalJSON(b []byte) error {
	var parts []string
	if err := json.Unmarshal(b, &parts); err != nil {
		return err
	}
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return fmt.Errorf("a vector token is three non-empty parts, got %d", len(parts))
	}
	*t = token(strings.Join(parts, "."))
	return nil
}

type vectors struct {
	Now        int64           `json:"now"`
	JWKS       json.RawMessage `json:"jwks"`
	OK         string          `json:"-"`
	Nonmember  string          `json:"-"`
	KeyholeAud string          `json:"-"`
	Expired    string          `json:"-"`
	Future     string          `json:"-"`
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
	var tokens struct {
		OK         token `json:"ok"`
		Nonmember  token `json:"nonmember"`
		KeyholeAud token `json:"keyhole_aud"`
		Expired    token `json:"expired"`
		Future     token `json:"future"`
	}
	if err := json.Unmarshal(raw, &tokens); err != nil {
		t.Fatal(err)
	}
	v.OK, v.Nonmember, v.KeyholeAud = string(tokens.OK), string(tokens.Nonmember), string(tokens.KeyholeAud)
	v.Expired, v.Future = string(tokens.Expired), string(tokens.Future)
	return v
}

// A vector token is exactly three non-empty parts: a file edited into two,
// four or an empty part fails to load rather than testing something else.
func TestVectorTokenIsThreeParts(t *testing.T) {
	for name, raw := range map[string]string{
		"two parts":  `["a","b"]`,
		"four parts": `["a","b","c","d"]`,
		"empty part": `["a","","c"]`,
		"not a list": `"a.b.c"`,
	} {
		var tok token
		if err := json.Unmarshal([]byte(raw), &tok); err == nil {
			t.Errorf("%s: %s loaded as %q", name, raw, tok)
		}
	}
	var tok token
	if err := json.Unmarshal([]byte(`["h","p","s"]`), &tok); err != nil || tok != "h.p.s" {
		t.Errorf("three parts = %q, %v; want h.p.s", tok, err)
	}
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
	ver := NewVerifier("dispatch", v.JWKS, v.Now)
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
		if _, err := NewVerifier("dispatch", v.JWKS, v.Now).Verify(ctx, tc.jws, tc.now, noRefresh(t)); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %s", name, err, tc.want)
		}
	}
	// Inside the skew it still verifies.
	if _, err := NewVerifier("dispatch", v.JWKS, v.Now).Verify(ctx, v.OK, v.Now+TTL+Skew-1, noRefresh(t)); err != nil {
		t.Fatalf("within skew: %v", err)
	}
	if _, err := NewVerifier("dispatch", v.JWKS, v.Now).Verify(ctx, v.OK, v.Now-Skew, noRefresh(t)); err != nil {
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
		if _, err := NewVerifier("dispatch", s.jwks(), now).Verify(ctx, jws, now, noRefresh(t)); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %s", name, err, tc.want)
		}
	}
	// A junk assertion refused by the cheap checks never costs a refresh,
	// even with an unknown kid.
	jws := s.assertion(now, "j", func(h, p map[string]any) { h["kid"] = "nope"; p["aud"] = "keyhole" })
	if _, err := NewVerifier("dispatch", nil, now).Verify(ctx, jws, now, noRefresh(t)); !errors.Is(err, Audience) {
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
	v := NewVerifier("dispatch", nil, now)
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
	v := NewVerifier("dispatch", s1.jwks(), now)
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
	v := NewVerifier("dispatch", s.jwks(), now)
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
	v := NewVerifier("dispatch", []byte(set), now)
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

// A key set is refreshed at most every MaxKeyAge even when every assertion
// names a kid the verifier already knows: without the routine refresh, a
// key the control plane removed would stay accepted forever.
func TestKeysRefreshRoutineAtMostEvery5Minutes(t *testing.T) {
	ctx := context.Background()
	const now = 1_800_000_000
	s1, s2 := newSigner(t, "k1"), newSigner(t, "k2")
	serve := s1.jwks(s2)
	calls := 0
	refresh := func(context.Context) ([]byte, error) { calls++; return serve, nil }
	v := NewVerifier("dispatch", serve, now)

	// The age runs from the start-up fetch, not from the first use: an
	// assertion a second before the window still finds the set fresh.
	at := int64(now + MaxKeyAge - 1)
	if _, err := v.Verify(ctx, s1.assertion(at, "a", nil), at, refresh); err != nil || calls != 0 {
		t.Fatalf("just before the window: %v calls=%d", err, calls)
	}

	// The control plane removes k1. At the window the routine refresh
	// installs the new set, retiring k1 for the longest assertion lifetime.
	serve = s2.jwks()
	at = now + MaxKeyAge
	if _, err := v.Verify(ctx, s2.assertion(at, "c", nil), at, refresh); err != nil || calls != 1 {
		t.Fatalf("at the window: %v calls=%d", err, calls)
	}
	// An assertion signed while k1 was current is still valid inside its
	// own lifetime.
	if _, err := v.Verify(ctx, s1.assertion(at, "d", nil), at, noRefresh(t)); err != nil {
		t.Fatalf("a retired key within its window: %v", err)
	}
	// Past it, the removed key is refused. Only now may the unknown-kid
	// path fetch again (the kid really is gone from the new set).
	gone := at + TTL + 2*Skew + 1
	if _, err := v.Verify(ctx, s1.assertion(gone, "e", nil), gone, refresh); !errors.Is(err, UnknownKey) {
		t.Fatalf("past the window: %v", err)
	}
}

// A routine refresh that fails leaves the current key set in place, whether
// the fetch returns no bytes at all or returns a set that installs nothing.
// A fetch that returns a usable set *and* an error is the case the install
// site refuses; TestARoutineRefreshThatReturnsKeysAndAnErrorInstallsNothing
// pins that one, which this test's nil-bytes case cannot.
func TestRoutineRefreshFailureKeepsTheKeys(t *testing.T) {
	ctx := context.Background()
	const now = 1_800_000_000
	s := newSigner(t, "k1")
	for name, bad := range map[string]RefreshFunc{
		"an empty set":                     func(context.Context) ([]byte, error) { return []byte(`{"keys":[]}`), nil },
		"a fetch that fails with no bytes": func(context.Context) ([]byte, error) { return nil, fmt.Errorf("down") },
	} {
		v := NewVerifier("dispatch", s.jwks(), now)
		if _, err := v.Verify(ctx, s.assertion(now, "a", nil), now, noRefresh(t)); err != nil {
			t.Fatal(err)
		}
		at := int64(now + MaxKeyAge)
		if _, err := v.Verify(ctx, s.assertion(at, "b", nil), at, bad); err != nil {
			t.Fatalf("%s: a failed routine refresh emptied the keys: %v", name, err)
		}
	}
}

// A routine refresh whose fetch returns a usable set and an error installs
// nothing: the install site's error check is what refuses it, not the
// empty-set guard. A kid only the returned set knows must stay unknown.
func TestARoutineRefreshThatReturnsKeysAndAnErrorInstallsNothing(t *testing.T) {
	ctx := context.Background()
	const now = 1_800_000_000
	s1, s2 := newSigner(t, "k1"), newSigner(t, "k2")
	fetch := func(context.Context) ([]byte, error) { return s2.jwks(), fmt.Errorf("truncated") }
	v := NewVerifier("dispatch", s1.jwks(), now)

	at := int64(now + MaxKeyAge)
	if _, err := v.Verify(ctx, s1.assertion(at, "a", nil), at, fetch); err != nil {
		t.Fatalf("the current key after a routine fetch that errored: %v", err)
	}
	if _, err := v.Verify(ctx, s2.assertion(at, "b", nil), at, fetch); !errors.Is(err, KeysUnavailable) {
		t.Fatalf("a kid only the errored fetch knew: %v, want KeysUnavailable", err)
	}
}

// A successful routine refresh answered every kid question, so it starts the
// unknown-kid window: an unknown kid one second later waits for it instead
// of fetching again.
func TestASuccessfulRoutineRefreshStartsTheUnknownKidWindow(t *testing.T) {
	ctx := context.Background()
	const now = 1_800_000_000
	s1, s2 := newSigner(t, "k1"), newSigner(t, "k2")
	serve := func(context.Context) ([]byte, error) { return s2.jwks(), nil }
	v := NewVerifier("dispatch", s1.jwks(), now)

	at := int64(now + MaxKeyAge)
	if _, err := v.Verify(ctx, s1.assertion(at, "a", nil), at, serve); err != nil {
		t.Fatalf("the routine refresh: %v", err)
	}
	anon := newSigner(t, "kx")
	if _, err := v.Verify(ctx, anon.assertion(at+1, "b", nil), at+1, noRefresh(t)); !errors.Is(err, UnknownKey) {
		t.Fatalf("an unknown kid just after a routine refresh: %v, want UnknownKey", err)
	}
}

// A successful unknown-kid fetch starts the routine window too: the next
// request does not pay for another fetch for the whole key age.
func TestAnUnknownKidFetchStartsTheRoutineWindow(t *testing.T) {
	ctx := context.Background()
	const now = 1_800_000_000
	s1, s2 := newSigner(t, "k1"), newSigner(t, "k2")
	serve := func(context.Context) ([]byte, error) { return s2.jwks(), nil }
	// Ten seconds into the age, so the routine refresh is not due at now and
	// the only fetch here is the unknown kid's.
	v := NewVerifier("dispatch", s1.jwks(), now-10)

	anon := newSigner(t, "kx")
	if _, err := v.Verify(ctx, anon.assertion(now, "a", nil), now, serve); !errors.Is(err, UnknownKey) {
		t.Fatalf("an unknown kid: %v, want UnknownKey", err)
	}
	at := int64(now + MaxKeyAge - 5)
	if _, err := v.Verify(ctx, s2.assertion(at, "b", nil), at, noRefresh(t)); err != nil {
		t.Fatalf("a known kid before the window from the unknown-kid fetch: %v", err)
	}
}

// A failed routine refresh must not spend the unknown-kid window: a kid the
// control plane has just rotated in still fetches at once.
func TestAFailedRoutineRefreshDoesNotBlockAnUnknownKid(t *testing.T) {
	ctx := context.Background()
	const now = 1_800_000_000
	s1, s2 := newSigner(t, "k1"), newSigner(t, "k2")
	serve := s1.jwks()
	calls := 0
	fail := true
	refresh := func(context.Context) ([]byte, error) {
		calls++
		if fail {
			return nil, fmt.Errorf("down")
		}
		return serve, nil
	}
	v := NewVerifier("dispatch", serve, now)

	// The routine refresh at the window fails.
	at := int64(now + MaxKeyAge)
	if _, err := v.Verify(ctx, s1.assertion(at, "a", nil), at, refresh); err != nil || calls != 1 {
		t.Fatalf("a failed routine refresh: %v calls=%d", err, calls)
	}
	// The control plane rotates in k2, and the next assertion names it at
	// once: the kid path fetches, it does not wait out MinRefresh.
	fail = false
	serve = s1.jwks(s2)
	at++
	if _, err := v.Verify(ctx, s2.assertion(at, "b", nil), at, refresh); err != nil || calls != 2 {
		t.Fatalf("a kid rotated in after a failed routine refresh: %v calls=%d", err, calls)
	}
}

// A clock that jumps backwards is measured as the distance it moved, so it
// neither refreshes early nor leaves a service without keys until it
// catches up.
func TestPacingSurvivesAClockSetBack(t *testing.T) {
	const now = 1_800_000_000
	v := NewVerifier("dispatch", nil, now)
	// One second behind the start-up fetch: one second of age.
	if v.dueForRefresh(now - 1) {
		t.Fatal("a clock one second back made a routine refresh due")
	}
	// Back by more than the window: as much age as it moved, so it fetches.
	if !v.dueForRefresh(now - MaxKeyAge - 1) {
		t.Fatal("a clock set back more than the window did not refresh")
	}
	// That attempt is marked: the same instant again is not due.
	if v.dueForRefresh(now - MaxKeyAge - 1) {
		t.Fatal("the routine refresh was due twice")
	}

	// The unknown-kid window behaves the same way.
	if !v.mayRefresh(now) {
		t.Fatal("a first unknown kid may not refresh")
	}
	if v.mayRefresh(now - 1) {
		t.Fatal("a clock one second back reopened the unknown-kid window")
	}
	if !v.mayRefresh(now - MinRefresh - 1) {
		t.Fatal("a clock set back more than the window did not allow a fetch")
	}
}

// The jti prune runs at most once a second. A stale entry planted after a
// prune survives further verifies in the same second and goes on the next.
func TestJtiPruneRunsAtMostOnceASecond(t *testing.T) {
	ctx := context.Background()
	const now = 1_800_000_000
	s := newSigner(t, "k1")
	v := NewVerifier("dispatch", s.jwks(), now)
	if _, err := v.Verify(ctx, s.assertion(now, "a", nil), now, noRefresh(t)); err != nil {
		t.Fatal(err)
	}
	v.seenMu.Lock()
	v.jtis["stale"] = now - Skew - 1 // already past exp + skew
	v.seenMu.Unlock()

	// Same second: the guard skips the prune, so it is still remembered.
	if _, err := v.Verify(ctx, s.assertion(now, "b", nil), now, noRefresh(t)); err != nil {
		t.Fatal(err)
	}
	v.seenMu.Lock()
	_, kept := v.jtis["stale"]
	v.seenMu.Unlock()
	if !kept {
		t.Fatal("pruned twice in one second")
	}

	// The next second prunes it.
	if _, err := v.Verify(ctx, s.assertion(now+1, "c", nil), now+1, noRefresh(t)); err != nil {
		t.Fatal(err)
	}
	v.seenMu.Lock()
	_, kept = v.jtis["stale"]
	v.seenMu.Unlock()
	if kept {
		t.Fatal("a stale jti survived the next second")
	}
}
