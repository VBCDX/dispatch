package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/store"
	"github.com/VBCDX/dispatch/internal/store/storetest"
	"github.com/VBCDX/dispatch/internal/vbcdx"
)

// fakeControl is the control plane's pointer route, answering each offer
// by its recipient from a script.
type fakeControl struct {
	mu     sync.Mutex
	offers []vbcdx.PointerOffer
	answer func(o vbcdx.PointerOffer) (vbcdx.OfferResult, error)
}

func (f *fakeControl) Offer(_ context.Context, o vbcdx.PointerOffer) (vbcdx.OfferResult, error) {
	f.mu.Lock()
	f.offers = append(f.offers, o)
	f.mu.Unlock()
	return f.answer(o)
}

func (f *fakeControl) take() []vbcdx.PointerOffer {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.offers
	f.offers = nil
	return out
}

// pushRig is a store with one targeted message per recipient, created at
// t0, and a fake control plane.
type pushRig struct {
	t    *testing.T
	h    *harness
	ctl  *fakeControl
	t0   time.Time
	ids  map[string]string // recipient id → its delivery id
	seqs map[string]uint64
}

func newPushRig(t *testing.T, b storetest.Backend, recipients ...store.Recipient) *pushRig {
	t.Helper()
	h := seededHarness(t, b)
	r := &pushRig{t: t, h: h, ctl: &fakeControl{}, t0: time.UnixMilli(time.Now().UnixMilli()).UTC(),
		ids: map[string]string{}, seqs: map[string]uint64{}}
	ctx := context.Background()
	for i, rc := range recipients {
		id := fmt.Sprintf("msg_push%d", i)
		seq := uint64(100 + i)
		if _, err := h.st.ArchiveMessage(ctx, store.ArchivedMessage{
			ID: id, OrgID: "org_acme", WorkspaceID: relWS, AuthorKind: "user", AuthorID: "u_dana",
			Body: "secret body " + id, CreatedAt: r.t0.Add(time.Duration(i) * time.Millisecond), Trk: "trk_" + id,
			StreamSeq: seq, To: []store.Recipient{rc},
		}); err != nil {
			t.Fatal(err)
		}
		ds, err := h.st.ListDeliveries(ctx, "org_acme", relWS, rc, store.DeliveryFilter{State: "pending"})
		if err != nil || len(ds) != 1 {
			t.Fatalf("%v's delivery: %+v %v", rc, ds, err)
		}
		r.ids[rc.ID], r.seqs[rc.ID] = ds[0].ID, seq
	}
	return r
}

// round runs one emitter round at t0+at.
func (r *pushRig) round(at time.Duration) {
	r.t.Helper()
	if err := r.h.srv.pushRound(context.Background(), r.ctl, r.t0.Add(at)); err != nil {
		r.t.Fatal(err)
	}
}

// row is a delivery's state, read back through the store.
func (r *pushRig) row(rc store.Recipient) (state string, attempts int) {
	r.t.Helper()
	for _, st := range store.DeliveryStates {
		ds, err := r.h.st.ListDeliveries(context.Background(), "org_acme", relWS, rc, store.DeliveryFilter{State: st})
		if err != nil {
			r.t.Fatal(err)
		}
		for _, d := range ds {
			if d.ID == r.ids[rc.ID] {
				return d.State, d.Attempts
			}
		}
	}
	r.t.Fatalf("no delivery for %v", rc)
	return "", 0
}

// lastClass is a delivery's last_error_class, read from the table.
func (r *pushRig) lastClass(rc store.Recipient) string {
	r.t.Helper()
	var c *string
	if err := r.h.st.DB().QueryRow(`SELECT last_error_class FROM deliveries WHERE id = '` + r.ids[rc.ID] + `'`).Scan(&c); err != nil {
		r.t.Fatal(err)
	}
	if c == nil {
		return ""
	}
	return *c
}

func offeredTo(offers []vbcdx.PointerOffer) map[string]int {
	out := map[string]int{}
	for _, o := range offers {
		out[o.Recipient.ID]++
	}
	return out
}

var (
	pBob   = store.Recipient{Kind: "user", ID: "usr_bob"}
	pDee   = store.Recipient{Kind: "user", ID: "usr_dee"}
	pAgent = store.Recipient{Kind: "agent", ID: "ag_robot"}
)

// A routed offer is one try, offered again only after the ack window; an
// offer carries the pointer only, with attempt counting from 1.
func TestPushRoutedOfferIsATry(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		r := newPushRig(t, b, pBob)
		r.ctl.answer = func(vbcdx.PointerOffer) (vbcdx.OfferResult, error) {
			return vbcdx.OfferResult{Routed: 1, Streams: 1}, nil
		}
		r.round(0)
		got := r.ctl.take()
		if len(got) != 1 {
			t.Fatalf("offers %+v", got)
		}
		want := vbcdx.PointerOffer{Org: "org_acme", Recipient: vbcdx.PointerRecipient{Kind: "user", ID: "usr_bob"},
			Item: vbcdx.PointerItem{WS: relWS, MsgID: "msg_push0", Seq: r.seqs["usr_bob"], DeliveryID: r.ids["usr_bob"]}, Attempt: 1}
		if got[0] != want {
			t.Fatalf("offer = %+v, want %+v", got[0], want)
		}
		if st, n := r.row(pBob); st != "pending" || n != 1 {
			t.Fatalf("after a routed offer: %s, %d tries", st, n)
		}
		r.round(pushAckWindow - time.Second)
		if got := r.ctl.take(); len(got) != 0 {
			t.Fatalf("re-offered inside the ack window: %+v", got)
		}
		r.round(pushAckWindow)
		if got := r.ctl.take(); len(got) != 1 || got[0].Attempt != 2 {
			t.Fatalf("after the window: %+v", got)
		}
	})
}

// Ten routed offers with no ack fail the delivery as unacked, without an
// eleventh offer; an ack that lands first stops it at once.
func TestPushTenUnackedTriesFail(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		r := newPushRig(t, b, pBob, pDee)
		r.ctl.answer = func(vbcdx.PointerOffer) (vbcdx.OfferResult, error) {
			return vbcdx.OfferResult{Routed: 1, Streams: 1}, nil
		}
		at := time.Duration(0)
		for i := 1; i <= pushMaxTries; i++ {
			r.round(at)
			if n := offeredTo(r.ctl.take())["usr_bob"]; n != 1 {
				t.Fatalf("try %d: bob offered %d times", i, n)
			}
			at += pushAckWindow
			if i == 1 {
				// Dee acks after her first offer: she is never offered again.
				if _, _, err := r.h.st.AckDelivery(context.Background(), "org_acme", relWS, pDee, r.ids["usr_dee"], "push", r.t0); err != nil {
					t.Fatal(err)
				}
			}
		}
		r.round(at)
		if got := offeredTo(r.ctl.take()); got["usr_bob"] != 0 || got["usr_dee"] != 0 {
			t.Fatalf("offered after the last try: %v", got)
		}
		if st, n := r.row(pBob); st != "failed" || n != pushMaxTries || r.lastClass(pBob) != pushClassUnacked {
			t.Fatalf("bob: %s, %d tries, class %q", st, n, r.lastClass(pBob))
		}
		if st, _ := r.row(pDee); st != "acked" {
			t.Fatalf("dee: %s", st)
		}
	})
}

// What each answer does to a delivery. One rig, one recipient per row, so
// every class runs on one harness.
func TestPushOutcomeClasses(t *testing.T) {
	t.Parallel()
	rows := []struct {
		name     string
		res      vbcdx.OfferResult
		err      error
		state    string
		class    string
		terminal bool
	}{
		{"no stream", vbcdx.OfferResult{Reason: "no_stream"}, nil, "pending", "no_stream", false},
		{"backpressure", vbcdx.OfferResult{Reason: "backpressure"}, nil, "pending", "backpressure", false},
		{"an unknown reason", vbcdx.OfferResult{Reason: "new_reason"}, nil, "pending", "new_reason", false},
		{"no reason at all", vbcdx.OfferResult{}, nil, "pending", "unrouted", false},
		{"no answer", vbcdx.OfferResult{}, errors.New("connection refused"), "pending", pushClassTransport, false},
		{"not a member", vbcdx.OfferResult{Reason: "recipient"}, nil, "failed", "recipient", true},
		{"no such workspace", vbcdx.OfferResult{Reason: "workspace"}, nil, "failed", "workspace", true},
		{"service not enabled", vbcdx.OfferResult{Reason: "service"}, nil, "failed", "service", true},
	}
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		who := make([]store.Recipient, len(rows))
		byID := map[string]int{}
		for i := range rows {
			who[i] = store.Recipient{Kind: "user", ID: fmt.Sprintf("usr_row%d", i)}
			byID[who[i].ID] = i
		}
		r := newPushRig(t, b, who...)
		r.ctl.answer = func(o vbcdx.PointerOffer) (vbcdx.OfferResult, error) {
			row := rows[byID[o.Recipient.ID]]
			return row.res, row.err
		}
		r.round(0)
		if got := offeredTo(r.ctl.take()); len(got) != len(rows) {
			t.Fatalf("first round offered %v", got)
		}
		for i, row := range rows {
			if st, n := r.row(who[i]); st != row.state || n != 0 || r.lastClass(who[i]) != row.class {
				t.Errorf("%s: %s, %d tries, class %q; want %s, 0, %q", row.name, st, n, r.lastClass(who[i]), row.state, row.class)
			}
		}
		// Nothing is offered again before the first backoff ...
		r.round(pushBackoffMin - time.Second)
		if got := r.ctl.take(); len(got) != 0 {
			t.Fatalf("re-offered before the backoff: %+v", got)
		}
		// ... then each pending one exactly once, still as its first try;
		// a failed one never again.
		r.round(pushBackoffMin)
		got := r.ctl.take()
		seen := offeredTo(got)
		for i, row := range rows {
			if want := map[bool]int{false: 1, true: 0}[row.terminal]; seen[who[i].ID] != want {
				t.Errorf("%s: offered %d times after the backoff, want %d", row.name, seen[who[i].ID], want)
			}
		}
		for _, o := range got {
			if o.Attempt != 1 {
				t.Errorf("%s re-offered as attempt %d: an unrouted offer counted", o.Recipient.ID, o.Attempt)
			}
		}
	})
}

// A rate limit ends the round: nothing is recorded for it, and the rest
// stay due for the next round.
func TestPushRateLimitStopsTheRound(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		r := newPushRig(t, b, pBob, pDee)
		limited := true
		r.ctl.answer = func(vbcdx.PointerOffer) (vbcdx.OfferResult, error) {
			if limited {
				return vbcdx.OfferResult{}, vbcdx.ErrRateLimited
			}
			return vbcdx.OfferResult{Routed: 1, Streams: 1}, nil
		}
		r.round(0)
		if got := r.ctl.take(); len(got) != 1 {
			t.Fatalf("the round went on past the limit: %+v", got)
		}
		if st, n := r.row(pBob); st != "pending" || n != 0 || r.lastClass(pBob) != "" {
			t.Fatalf("bob after the limit: %s %d %q", st, n, r.lastClass(pBob))
		}
		limited = false
		r.round(time.Second)
		if got := offeredTo(r.ctl.take()); got["usr_bob"] != 1 || got["usr_dee"] != 1 {
			t.Fatalf("the next round: %v", got)
		}
	})
}

// Only people whose setting is push are offered: an agent (core streams
// are users' only) and a person who chose pull never are, and their
// deliveries stay pending for pull.
func TestPushOffersOnlyPushUsers(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		r := newPushRig(t, b, pBob, pDee, pAgent)
		if _, err := r.h.st.SetDeliverySetting(context.Background(), "org_acme", pDee, store.DeliveryPull, "usr_dee", r.t0); err != nil {
			t.Fatal(err)
		}
		r.ctl.answer = func(vbcdx.PointerOffer) (vbcdx.OfferResult, error) {
			return vbcdx.OfferResult{Routed: 1, Streams: 1}, nil
		}
		r.round(0)
		if got := offeredTo(r.ctl.take()); len(got) != 1 || got["usr_bob"] != 1 {
			t.Fatalf("offered %v, want only bob", got)
		}
		for _, rc := range []store.Recipient{pDee, pAgent} {
			if st, n := r.row(rc); st != "pending" || n != 0 {
				t.Fatalf("%v: %s %d", rc, st, n)
			}
		}
		// Switching back to push makes dee's delivery offerable.
		if _, err := r.h.st.SetDeliverySetting(context.Background(), "org_acme", pDee, store.DeliveryPush, "usr_dee", r.t0); err != nil {
			t.Fatal(err)
		}
		r.round(time.Second)
		if got := offeredTo(r.ctl.take()); got["usr_dee"] != 1 {
			t.Fatalf("after push: %v", got)
		}
	})
}

// A delivery still pending after the stream's retention is failed as
// expired, pushed or pulled, and never offered again.
func TestPushPendingExpires(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		r := newPushRig(t, b, pBob, pAgent)
		r.ctl.answer = func(vbcdx.PointerOffer) (vbcdx.OfferResult, error) {
			return vbcdx.OfferResult{Reason: "no_stream"}, nil
		}
		r.round(pushMaxAge - time.Second)
		if got := r.ctl.take(); len(got) != 1 {
			t.Fatalf("just inside the age: %+v", got)
		}
		r.round(pushMaxAge + time.Second)
		if got := r.ctl.take(); len(got) != 0 {
			t.Fatalf("an expired delivery was offered: %+v", got)
		}
		for _, rc := range []store.Recipient{pBob, pAgent} {
			if st, _ := r.row(rc); st != "failed" || r.lastClass(rc) != "expired" {
				t.Fatalf("%v: %s %q", rc, st, r.lastClass(rc))
			}
		}
	})
}

// A store failure ends the round with an error, at each of its steps.
func TestPushRoundStoreFailures(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{`DROP TABLE delivery_settings`, `DROP TABLE deliveries`} {
		t.Run(sql, func(t *testing.T) {
			storetest.Run(t, func(t *testing.T, b storetest.Backend) {
				r := newPushRig(t, b, pBob)
				r.ctl.answer = func(vbcdx.PointerOffer) (vbcdx.OfferResult, error) { return vbcdx.OfferResult{Routed: 1}, nil }
				if _, err := r.h.st.DB().Exec(sql); err != nil {
					t.Fatal(err)
				}
				if err := r.h.srv.pushRound(context.Background(), r.ctl, r.t0); err == nil {
					t.Fatal("no error")
				}
			})
		})
	}
}

func TestPushBackoff(t *testing.T) {
	t.Parallel()
	for n, want := range map[int]time.Duration{
		1: pushBackoffMin, 2: 2 * pushBackoffMin, 3: 4 * pushBackoffMin, 8: 128 * pushBackoffMin,
		9: pushBackoffMax, 50: pushBackoffMax,
	} {
		if got := pushBackoff(n); got != want {
			t.Errorf("pushBackoff(%d) = %s, want %s", n, got, want)
		}
	}
}

// RunPush keeps going until its context ends: a failed round is logged
// and the next tick runs another.
func TestRunPushTicksAndSurvivesAFailedRound(t *testing.T) {
	t.Parallel()
	storetest.Run(t, func(t *testing.T, b storetest.Backend) {
		r := newPushRig(t, b, pBob)
		offered := make(chan struct{}, 100)
		r.ctl.answer = func(vbcdx.PointerOffer) (vbcdx.OfferResult, error) {
			offered <- struct{}{}
			return vbcdx.OfferResult{Reason: "no_stream"}, nil
		}
		// Every round sees bob due: the clock stands still past his backoff.
		at := r.t0
		r.h.srv.now = func() time.Time { at = at.Add(time.Hour); return at }
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() { r.h.srv.RunPush(ctx, r.ctl, 10*time.Millisecond); close(done) }()
		for i := 0; i < 2; i++ {
			select {
			case <-offered:
			case <-time.After(wsEventWait):
				t.Fatalf("round %d never offered", i+1)
			}
		}
		// Now every round fails; the loop must keep running, not exit.
		if _, err := r.h.st.DB().Exec(`DROP TABLE delivery_settings`); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		select {
		case <-done:
			t.Fatal("RunPush stopped on a failed round")
		default:
		}
		cancel()
		<-done
	})
}
