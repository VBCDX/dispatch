package auth

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The password verifier refuses a candidate longer than the policy before it
// does any hashing work, whatever the stored hash says.
func TestVerifyPasswordRefusesAnOverlongCandidate(t *testing.T) {
	h := HashPassword("correct horse battery")
	ok, err := VerifyPassword(h, strings.Repeat("x", MaxPasswordLen+1))
	if ok || err != nil {
		t.Fatalf("VerifyPassword(overlong) = %v, %v; want false, nil (refused, not an error)", ok, err)
	}
}

// A hash whose parameter field cannot be read, and one whose key decodes to
// nothing, are both malformed: neither may reach argon2.
func TestVerifyPasswordRejectsUnreadableHashes(t *testing.T) {
	for name, h := range map[string]string{
		"unreadable parameters": "$argon2id$v=19$m=lots,t=2,p=1$c2FsdHNhbHQ$aGFzaA",
		"empty key":             "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHQ$",
	} {
		ok, err := VerifyPassword(h, "correct horse battery")
		if ok || !errors.Is(err, errMalformedHash) {
			t.Errorf("%s: VerifyPassword = %v, %v; want false, errMalformedHash", name, ok, err)
		}
	}
}

// At the key cap the limiter and the backoff drop expired buckets first: once
// every bucket has expired, one new key clears the map instead of evicting a
// live entry one at a time.
func TestLimiterAndBackoffDropExpiredKeysAtTheCap(t *testing.T) {
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }

	l := NewLimiter(1, time.Minute)
	l.now = clock
	for i := 0; i <= maxKeys; i++ {
		l.Fail("l-" + strconv.Itoa(i))
	}
	if len(l.hits) > maxKeys {
		t.Fatalf("limiter holds %d buckets before expiry, want at most %d", len(l.hits), maxKeys)
	}
	now = now.Add(2 * time.Minute) // every bucket has expired
	l.Fail("l-fresh")
	if len(l.hits) != 1 || l.hits["l-fresh"] == nil {
		t.Fatalf("after the window the limiter holds %d buckets (%v), want only the new key", len(l.hits), l.hits)
	}

	now = time.Unix(1000, 0)
	b := NewBackoff(0, time.Second, time.Minute, time.Minute)
	b.now = clock
	for i := 0; i <= maxKeys; i++ {
		b.Fail("b-" + strconv.Itoa(i))
	}
	if len(b.hits) > maxKeys {
		t.Fatalf("backoff holds %d buckets before expiry, want at most %d", len(b.hits), maxKeys)
	}
	now = now.Add(2 * time.Minute)
	b.Fail("b-fresh")
	if len(b.hits) != 1 || b.hits["b-fresh"] == nil {
		t.Fatalf("after the window the backoff holds %d buckets (%v), want only the new key", len(b.hits), b.hits)
	}
}

// A sealed value that is not base64, or shorter than a nonce, is refused by
// Open before any AEAD work.
func TestOpenRejectsAMalformedSealedValue(t *testing.T) {
	s := NewSealer("a-secret-that-is-long-enough-for-the-check")
	for _, sealed := range []string{"not base64!", "AAAA"} {
		if _, err := s.Open("p", sealed); err == nil || !strings.Contains(err.Error(), "malformed sealed value") {
			t.Errorf("Open(%q) = %v, want the malformed-value error", sealed, err)
		}
	}
}
