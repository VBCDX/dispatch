package config

import (
	"strings"
	"testing"
)

// canary looks like a pasted secret: a value no message may ever repeat.
const canary = "Zq9.SECRET-canary"

// TestConfigErrorsNeverEchoASetting is the behaviour guard behind the rule in
// config.go: no error may repeat a setting's value (a URL can carry a password,
// and the rest is whatever was pasted). Every variable the loader reads is set
// to a canary, one loader run each, in the default mode and with single sign-on
// on, and no error text may contain it.
//
// The key list comes from the loader itself (loaderKeys), so a new setting is
// covered the day it is added. The refused-count floor is the old scan's
// "found N formatted errors" check: it fails if the loader stops reporting
// errors at all, which would make every row pass for the wrong reason.
func TestConfigErrorsNeverEchoASetting(t *testing.T) {
	keys := envKeys(t)
	baselines := []struct {
		name  string
		build map[string]string
	}{
		{"default", nil},
		{"single sign-on", map[string]string{
			"AUTH_MODE":          "both",
			"OIDC_ISSUER":        "https://id.example.com",
			"OIDC_CLIENT_ID":     "dispatch",
			"OIDC_CLIENT_SECRET": "not-the-canary",
		}},
	}
	for _, b := range baselines {
		t.Run(b.name, func(t *testing.T) {
			env := func(key, value string) func(string) string {
				return func(k string) string {
					if k == key {
						return value
					}
					return b.build[k]
				}
			}
			if _, err := load(env("", "")); err != nil {
				t.Fatalf("the baseline must load cleanly, or every row below passes for the wrong reason: %v", err)
			}
			refused := 0
			for _, key := range keys {
				t.Run(key, func(t *testing.T) {
					_, err := load(env(key, canary))
					if err == nil {
						return
					}
					refused++
					if strings.Contains(err.Error(), canary) {
						t.Fatalf("the error for %s repeats the value: %v", key, err)
					}
				})
			}
			if refused < 12 {
				t.Fatalf("only %d of %d settings were refused with a canary; the loader's error paths are not being exercised", refused, len(keys))
			}
		})
	}
}

// TestConfigErrorValuesAreDerivedNotEchoed pins the two messages that do print
// something. One prints a variable's name; the other prints the redirect URL
// derived from PUBLIC_URL (checked above: no user, no password), never the
// value that was rejected.
func TestConfigErrorValuesAreDerivedNotEchoed(t *testing.T) {
	t.Run("a required setting is named, not quoted", func(t *testing.T) {
		_, err := load(func(k string) string {
			if k == "AUTH_MODE" {
				return "zitadel"
			}
			return ""
		})
		if err == nil || !strings.Contains(err.Error(), "OIDC_ISSUER is required when AUTH_MODE is zitadel") {
			t.Fatalf("want the message to name OIDC_ISSUER and the mode, got %v", err)
		}
	})

	t.Run("a rejected redirect URL is not echoed", func(t *testing.T) {
		const given = "https://" + canary + ".example.net/callback"
		_, err := load(func(k string) string {
			switch k {
			case "AUTH_MODE":
				return "zitadel"
			case "OIDC_ISSUER":
				return "https://id.example.com"
			case "OIDC_CLIENT_ID":
				return "dispatch"
			case "OIDC_CLIENT_SECRET":
				return "not-the-canary"
			case "PUBLIC_URL":
				return "https://dispatch.example.com"
			case "OIDC_REDIRECT_URL":
				return given
			}
			return ""
		})
		if err == nil {
			t.Fatal("a redirect URL that is not PUBLIC_URL + /auth/oidc/callback must be refused")
		}
		if strings.Contains(err.Error(), canary) {
			t.Fatalf("the given value was echoed: %v", err)
		}
		if !strings.Contains(err.Error(), "https://dispatch.example.com/auth/oidc/callback") {
			t.Fatalf("want the expected URL derived from PUBLIC_URL, got %v", err)
		}
	})

	// A parse error that quotes its input is the classic way a value leaks back
	// out, so PUBLIC_URL is also tried in the shapes url.Parse rejects or trims.
	t.Run("a URL parse failure does not echo the input", func(t *testing.T) {
		for _, v := range []string{
			"https://user:" + canary + "@dispatch.example.com",
			"https://dispatch.example.com:" + canary,
			"://" + canary,
			"https://dispatch.example.com/?" + canary + "=1",
		} {
			if _, err := load(func(k string) string {
				if k == "PUBLIC_URL" {
					return v
				}
				return ""
			}); err != nil && strings.Contains(err.Error(), canary) {
				t.Errorf("PUBLIC_URL=%q: the error repeats the value: %v", v, err)
			}
		}
	})
}

func TestValidListenAddr(t *testing.T) {
	for a, want := range map[string]bool{
		":8080": true, "127.0.0.1:8080": true, "[::1]:1": true, "0.0.0.0:65535": true, "host:443": true,
		":0": false, ":65536": false, "8080": false, ":x": false, "": false, "127.0.0.1": false, ":-1": false,
	} {
		if got := validListenAddr(a); got != want {
			t.Errorf("validListenAddr(%q) = %v, want %v", a, got, want)
		}
	}
}
