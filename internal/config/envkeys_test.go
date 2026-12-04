package config

import (
	"sort"
	"testing"
)

// loaderKeys is the loader's own list of the variables it reads, sorted: it
// runs load with a getenv that answers and notes every key. AUTH_MODE answers
// "both" so the single sign-on branch is read too. Because it is a run of the
// real loader, it cannot drift from the code the way a hand-kept list or a
// scan of the source can.
//
// It records the keys the loader reads on that one pass: a key read only on a
// branch this run does not take is invisible here, so such a key has to be
// added to the list explicitly (and then to .env.example with it).
func loaderKeys() []string {
	seen := map[string]bool{}
	_, _ = load(func(key string) string {
		seen[key] = true
		if key == "AUTH_MODE" {
			return string(AuthBoth)
		}
		return ""
	})
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// envKeys is loaderKeys with a floor: if the recorder breaks, the tests built
// on it fail loudly instead of passing over an empty list.
func envKeys(t *testing.T) []string {
	t.Helper()
	keys := loaderKeys()
	if len(keys) < 20 {
		t.Fatalf("load read only %d variables (%v); the recorder is broken", len(keys), keys)
	}
	return keys
}
