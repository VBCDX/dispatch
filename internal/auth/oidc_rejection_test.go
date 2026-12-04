package auth

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/auth/oidctest"
	"github.com/VBCDX/dispatch/internal/config"
)

// The callbacks below fail for reasons the server's sign-in tests only reach
// through a browser: a provider that is down when the callback lands, a grant
// without a code, a token response without an id_token, and an id_token whose
// claims do not fit. Each one must end the sign-in with its own error rather
// than a nil identity and a nil error.

const testRedirectURL = "http://127.0.0.1:9/auth/oidc/callback"

func testOIDC(issuer string) *OIDC {
	return NewOIDC(config.OIDC{
		Issuer: issuer, ClientID: "dispatch-test", ClientSecret: "test-secret",
		RedirectURL: testRedirectURL, PostLogoutRedirectURL: "http://127.0.0.1:9/",
		Scopes: []string{"openid"},
	}, false, NewSealer("a-test-sealer-secret"))
}

// startSignIn runs Start and returns the flow cookie it set and the provider
// URL the browser would be sent to.
func startSignIn(t *testing.T, o *OIDC) (*http.Cookie, *url.URL) {
	t.Helper()
	rec := httptest.NewRecorder()
	raw, err := o.Start(t.Context(), rec, false)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	var flowCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == oidcCookie {
			flowCookie = c
		}
	}
	if flowCookie == nil {
		t.Fatal("Start set no flow cookie")
	}
	authURL, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("Start returned %q: %v", raw, err)
	}
	return flowCookie, authURL
}

// callback delivers the provider's redirect to Callback with the flow cookie.
func callback(t *testing.T, o *OIDC, cookie *http.Cookie, q url.Values) (Identity, error) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/auth/oidc/callback?"+q.Encode(), nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	id, _, err := o.Callback(t.Context(), httptest.NewRecorder(), req)
	return id, err
}

// codeFromAuthorize plays the browser's part: it asks the provider's
// authorize endpoint for a code without following the redirect back.
func codeFromAuthorize(t *testing.T, authURL *url.URL) string {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	res, err := client.Get(authURL.String())
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	defer res.Body.Close()
	loc, err := url.Parse(res.Header.Get("Location"))
	if err != nil {
		t.Fatalf("authorize redirected to %q: %v", res.Header.Get("Location"), err)
	}
	return loc.Query().Get("code")
}

// discoveryIDP serves a discovery document with the end-session claim a test
// needs and a token endpoint with a fixed response. It signs nothing: it is
// for the failures that happen before an id_token is verified.
func discoveryIDP(t *testing.T, endSession json.RawMessage, token map[string]any) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		doc := map[string]any{
			"issuer":                 srv.URL,
			"authorization_endpoint": srv.URL + "/authorize",
			"token_endpoint":         srv.URL + "/token",
			"jwks_uri":               srv.URL + "/keys",
		}
		if endSession != nil {
			doc["end_session_endpoint"] = endSession
		}
		writeTestJSON(w, doc)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, token)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func writeTestJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// A discovery failure starts a two-second quiet period: the next attempt must
// answer at once instead of hammering a provider that is already down.
func TestOIDCDiscoveryFailureIsRetriedShortlyNotImmediately(t *testing.T) {
	var hits atomic.Int32
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "provider down", http.StatusInternalServerError)
	}))
	t.Cleanup(down.Close)

	o := testOIDC(down.URL)
	o.lastAttempt = time.Now() // the quiet period began with the attempt that failed
	if _, err := o.Start(t.Context(), httptest.NewRecorder(), false); err == nil ||
		!strings.Contains(err.Error(), "failed recently") {
		t.Fatalf("Start inside the quiet period = %v, want the retry-shortly error", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("Start fetched discovery %d time(s) inside the quiet period", n)
	}

	o.lastAttempt = time.Time{}
	if _, err := o.Start(t.Context(), httptest.NewRecorder(), false); err == nil ||
		!strings.Contains(err.Error(), "OpenID discovery") {
		t.Fatalf("Start after the quiet period = %v, want the discovery error", err)
	}
	if n := hits.Load(); n == 0 {
		t.Fatal("Start after the quiet period did not fetch discovery")
	}
}

// A discovery document whose end_session_endpoint is not a string is unusable:
// the client must report it at Start rather than carry a broken value.
func TestOIDCReportsADiscoveryDocumentItCannotRead(t *testing.T) {
	srv := discoveryIDP(t, json.RawMessage("42"), map[string]any{"access_token": "x", "token_type": "Bearer"})
	o := testOIDC(srv.URL)
	if _, err := o.Start(t.Context(), httptest.NewRecorder(), false); err == nil ||
		!strings.Contains(err.Error(), "read discovery document") {
		t.Fatalf("Start = %v, want the discovery-document error", err)
	}
}

// A callback that lands while the provider is unreachable ends the attempt
// with the discovery error, not a nil identity.
func TestOIDCCallbackReportsADiscoveryFailure(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	down.Close()
	o := testOIDC(down.URL)
	id, err := callback(t, o, nil, url.Values{})
	if err == nil || !strings.Contains(err.Error(), "OpenID discovery") {
		t.Fatalf("Callback = %v, want the discovery error", err)
	}
	if id != (Identity{}) {
		t.Fatalf("Callback returned identity %+v with the error", id)
	}
}

// A redirect with a matching state but no code is a provider error, not a
// sign-in with an empty identity.
func TestOIDCCallbackRejectsAFlowWithNoCode(t *testing.T) {
	idp := oidctest.New(t)
	o := testOIDC(idp.Issuer())
	cookie, _ := startSignIn(t, o)
	if _, err := callback(t, o, cookie, url.Values{"state": {flowState(t, o, cookie)}}); !errors.Is(err, ErrOIDCProvider) ||
		!strings.Contains(err.Error(), "no authorization code") {
		t.Fatalf("Callback without a code = %v, want the provider error", err)
	}
}

// flowState is the state Start put in the flow cookie, read back through the
// sealer so the test does not have to keep a second copy of it.
func flowState(t *testing.T, o *OIDC, cookie *http.Cookie) string {
	t.Helper()
	raw, err := o.sealer.Open(sealPurpose, cookie.Value)
	if err != nil {
		t.Fatalf("open the flow cookie: %v", err)
	}
	var f flow
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("flow cookie: %v", err)
	}
	return f.State
}

// A code the provider refuses to exchange ends the attempt with the exchange
// error, not a nil identity.
func TestOIDCCallbackReportsAFailedCodeExchange(t *testing.T) {
	srv := discoveryIDP(t, nil, map[string]any{"error": "invalid_grant"})
	o := testOIDC(srv.URL)
	cookie, authURL := startSignIn(t, o)
	state := authURL.Query().Get("state")
	_, err := callback(t, o, cookie, url.Values{"state": {state}, "code": {"bad-code"}})
	if err == nil || !strings.Contains(err.Error(), "exchange code") {
		t.Fatalf("Callback with a refused code = %v, want the exchange error", err)
	}
}

// A token response without an id_token cannot identify anyone: the attempt
// ends rather than returning an empty identity.
func TestOIDCCallbackRejectsATokenResponseWithoutAnIDToken(t *testing.T) {
	srv := discoveryIDP(t, nil, map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 300})
	o := testOIDC(srv.URL)
	cookie, authURL := startSignIn(t, o)
	_, err := callback(t, o, cookie, url.Values{"state": {authURL.Query().Get("state")}, "code": {"code"}})
	if err == nil || !strings.Contains(err.Error(), "no id_token") {
		t.Fatalf("Callback without an id_token = %v, want the no-id_token error", err)
	}
}

// An id_token whose claims do not fit (here a numeric sid) is rejected rather
// than yielding an identity with a zero session.
func TestOIDCCallbackRejectsClaimsItCannotRead(t *testing.T) {
	idp := oidctest.New(t)
	idp.IDTokenClaims = func(claims map[string]any) { claims["sid"] = 42 }
	o := testOIDC(idp.Issuer())
	cookie, authURL := startSignIn(t, o)
	code := codeFromAuthorize(t, authURL)
	_, err := callback(t, o, cookie, url.Values{"state": {authURL.Query().Get("state")}, "code": {code}})
	if err == nil || !strings.Contains(err.Error(), "id_token claims") {
		t.Fatalf("Callback with unreadable claims = %v, want the claims error", err)
	}
}

// Zitadel may send only a preferred_username; when the id_token has no name
// and userinfo has none either, the sign-in keeps the username as the name
// instead of ending with an empty one.
func TestOIDCCallbackFallsBackToPreferredUsername(t *testing.T) {
	idp := oidctest.New(t)
	idp.SetUser(oidctest.User{Subject: "user-223"})
	idp.IDTokenClaims = func(claims map[string]any) {
		claims["email"] = "zed@example.com"
		claims["preferred_username"] = "zed"
		delete(claims, "name")
	}
	o := testOIDC(idp.Issuer())
	cookie, authURL := startSignIn(t, o)
	code := codeFromAuthorize(t, authURL)
	id, err := callback(t, o, cookie, url.Values{"state": {authURL.Query().Get("state")}, "code": {code}})
	if err != nil {
		t.Fatalf("Callback: %v", err)
	}
	if id.Name != "zed" || id.Email != "zed@example.com" {
		t.Fatalf("identity = %+v, want the preferred_username as the name", id)
	}
}

// A provider with no end-session endpoint gets no logout redirect: the caller
// must get "" rather than a URL to nowhere.
func TestEndSessionURLIsEmptyWithoutAnEndpoint(t *testing.T) {
	srv := discoveryIDP(t, nil, nil)
	o := testOIDC(srv.URL)
	if got := o.EndSessionURL(t.Context(), "id-token"); got != "" {
		t.Fatalf("EndSessionURL = %q, want empty without an end-session endpoint", got)
	}
}

// An end-session endpoint that is not a parseable URL gets no redirect either.
func TestEndSessionURLIsEmptyForAnEndpointThatIsNotAURL(t *testing.T) {
	srv := discoveryIDP(t, json.RawMessage(`"http://exa mple.com/end"`), nil)
	o := testOIDC(srv.URL)
	if got := o.EndSessionURL(t.Context(), "id-token"); got != "" {
		t.Fatalf("EndSessionURL = %q, want empty for an unparseable endpoint", got)
	}
}
