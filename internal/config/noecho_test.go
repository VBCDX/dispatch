package config

import (
	"os"
	"regexp"
	"testing"
)

// TestConfigErrorsFormatNoValues guards config.go against a new error that
// repeats a setting's value (the old `got %q`): every fmt.Errorf there may
// use only %d (an entry number) and %w, except the formats listed, whose
// verbs print a setting's name or a value derived from checked settings.
func TestConfigErrorsFormatNoValues(t *testing.T) {
	src, err := os.ReadFile("config.go")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		`"%s is required when AUTH_MODE is %s"`: true, // the setting's name; the mode is checked above
		`"OIDC_REDIRECT_URL must be %q (PUBLIC_URL + /auth/oidc/callback); change PUBLIC_URL or unset OIDC_REDIRECT_URL"`: true, // derived, PUBLIC_URL has no user or password
	}
	calls := regexp.MustCompile(`(?:Errorf|Sprintf)\(("(?:[^"\\]|\\.)*")`).FindAllSubmatch(src, -1)
	if len(calls) < 5 {
		t.Fatalf("found %d formatted errors; the scan is broken", len(calls))
	}
	verb := regexp.MustCompile(`%[^dw%]`)
	for _, m := range calls {
		f := string(m[1])
		if verb.MatchString(f) && !allowed[f] {
			t.Errorf("config.go formats %s: an error may print only %%d and %%w (never a setting's value), or add it to the allowed list with a reason", f)
		}
	}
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
