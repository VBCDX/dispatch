package agentauth

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/store"
)

// R2's remaining statements in this package: the wait a caller can abandon,
// the two size guards on the negative and positive caches, and the two ways a
// background refresh declines to install its answer. Each row names the
// statements it covers.

// A caller that gives up does not wait for the shared load: it gets its own
// context's error, and the load carries on for everybody else.
func TestR2B11GetReportsACancelledWait(t *testing.T) {
	c, db, _ := newTest()
	db.gate = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.Get(ctx, "a", "w")
		done <- err
	}()
	waitFor(t, func() bool { return db.loads.Load() == 1 })
	cancel()
	select {
	case err := <-done:
		// cache.go:124-129: the caller's context, not the loader's answer.
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cache.go:127-128: Get = %v; want the context's error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cache.go:127-128: Get kept waiting after its context was cancelled")
	}
	// Let the shared load finish so nothing outlives the row.
	close(db.gate)
	waitFor(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.inflight) == 0
	})
}

// The negative cache is capped: at the limit it is cleared rather than grown,
// and the pair being looked up is then recorded as any other miss is.
func TestR2B11NegativeCacheAtItsLimitIsCleared(t *testing.T) {
	c, _, clk := newTest()
	c.mu.Lock()
	for i := range maxNegative {
		c.negative[key{fmt.Sprintf("agent-%d", i), "w"}] = clk.now().Add(time.Minute)
	}
	c.mu.Unlock()

	// The loader answers store.ErrNotFound (the fake's rows are empty).
	if _, err := c.Get(context.Background(), "a", "w"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("cache.go:145-151: Get = %v; want ErrUnauthenticated", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// cache.go:147-151: the full cache was cleared, then this miss recorded.
	if _, ok := c.negative[key{"a", "w"}]; !ok {
		t.Error("cache.go:148-151: the miss that found the cache full was not recorded")
	}
	if len(c.negative) != 1 {
		t.Errorf("cache.go:148-150: the negative cache holds %d entries; want only the new one", len(c.negative))
	}
}

// A refresh whose pair is no longer cached installs nothing: the entry may
// have been dropped by an invalidation or by an expiry while it ran.
func TestR2B11RefreshInstallsNothingForAPairThatIsGone(t *testing.T) {
	c, db, _ := newTest()
	db.set("a", "w", &store.AgentAccess{AgentID: "ag_1"})
	if _, err := c.Get(context.Background(), "a", "w"); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	delete(c.entries, key{"a", "w"})
	c.mu.Unlock()

	c.refresh(key{"a", "w"})

	c.mu.Lock()
	defer c.mu.Unlock()
	// cache.go:172-175: no entry, so nothing is put back.
	if _, ok := c.entries[key{"a", "w"}]; ok {
		t.Error("cache.go:173-175: a refresh of a dropped pair put it back")
	}
}

// A refresh that a concurrent invalidation raced is not installed either: the
// row it read may be older than the change the invalidation announced.
func TestR2B11RefreshInstallsNothingAcrossAnInvalidation(t *testing.T) {
	c, _, clk := newTest()
	k := key{"a", "w"}
	c.mu.Lock()
	c.entries[k] = &entry{access: store.AgentAccess{AgentID: "old"}, loadedAt: clk.now().Add(-time.Hour)}
	c.mu.Unlock()
	// The load lands while the invalidation is being processed, as a real one
	// would: it reads the row, then the invalidation arrives.
	c.load = func(context.Context, string, string, time.Time) (store.AgentAccess, error) {
		c.Invalidate(func(store.AgentAccess) bool { return false })
		return store.AgentAccess{AgentID: "new"}, nil
	}

	c.refresh(k)

	c.mu.Lock()
	defer c.mu.Unlock()
	// cache.go:173-175: the generation moved, so the answer is dropped.
	if e := c.entries[k]; e == nil || e.access.AgentID != "old" {
		t.Fatalf("cache.go:173-175: the raced answer was installed: %+v", c.entries[k])
	}
}

// A refresh whose load fails keeps the old answer and clears the refreshing
// flag, so the next lookup tries again instead of never refreshing again.
func TestR2B11RefreshKeepsTheOldAnswerWhenItsLoadFails(t *testing.T) {
	c, _, clk := newTest()
	k := key{"a", "w"}
	c.mu.Lock()
	c.entries[k] = &entry{
		access:     store.AgentAccess{AgentID: "ag_1"},
		loadedAt:   clk.now().Add(-time.Hour),
		refreshing: true,
	}
	c.mu.Unlock()
	c.load = func(context.Context, string, string, time.Time) (store.AgentAccess, error) {
		return store.AgentAccess{}, errors.New("r2b11 the database is down")
	}

	c.refresh(k)

	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[k]
	// cache.go:179-180: the old answer stays, and the flag is cleared.
	if e == nil || e.access.AgentID != "ag_1" {
		t.Fatalf("cache.go:179-180: a failed refresh dropped the old answer: %+v", e)
	}
	if e.refreshing {
		t.Error("cache.go:180: refreshing stayed set, so the entry never refreshes again")
	}
	if !e.loadedAt.Equal(clk.now()) {
		t.Errorf("cache.go:180: loadedAt = %v; want the failed load's time %v", e.loadedAt, clk.now())
	}
}

// The entry cache is capped: a new pair at the limit evicts one, so a busy
// process does not grow without bound.
func TestR2B11PutEvictsAtTheEntryLimit(t *testing.T) {
	c, _, clk := newTest()
	c.mu.Lock()
	for i := range maxEntries {
		c.entries[key{fmt.Sprintf("agent-%d", i), "w"}] = &entry{
			access:   store.AgentAccess{AgentID: fmt.Sprintf("ag_%d", i)},
			loadedAt: clk.now(),
		}
	}
	c.mu.Unlock()

	c.put(key{"new", "w"}, store.AgentAccess{AgentID: "ag_new"})

	c.mu.Lock()
	defer c.mu.Unlock()
	// cache.go:186-193: one evicted, the new one kept, the size unchanged.
	if len(c.entries) != maxEntries {
		t.Errorf("cache.go:188-190: the entry cache holds %d entries; want %d", len(c.entries), maxEntries)
	}
	if _, ok := c.entries[key{"new", "w"}]; !ok {
		t.Error("cache.go:193: the new entry was the one evicted")
	}
}
