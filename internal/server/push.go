package server

import (
	"context"
	"errors"
	"time"

	"github.com/VBCDX/dispatch/internal/bus"
	"github.com/VBCDX/dispatch/internal/store"
	"github.com/VBCDX/dispatch/internal/vbcdx"
)

// Push: Dispatch offers each pending push delivery to the control plane
// as a pointer, and the control plane hands it to the recipient's sidecar
// streams (the control plane's pointers route). The control plane keeps
// nothing, so Dispatch's delivery row is the only record: it is offered
// again until it is acked, fails, or expires.

// Offerer is the control plane's pointer route (vbcdx.PointerClient).
type Offerer interface {
	Offer(ctx context.Context, o vbcdx.PointerOffer) (vbcdx.OfferResult, error)
}

// Push timing and limits.
const (
	// pushMaxTries is how many routed offers a delivery gets before it is
	// failed: an offer the control plane routed to a stream and that no ack
	// followed within pushAckWindow.
	pushMaxTries = 10
	// pushAckWindow is how long a routed offer waits for its ack before it
	// is offered again: well past a runner's kill timeout, so a slow command
	// isn't woken twice.
	pushAckWindow = 10 * time.Minute
	// pushBackoffMin and pushBackoffMax bound the wait after an offer that
	// reached no stream (or the control plane didn't answer): doubling per
	// offer, capped.
	pushBackoffMin = 15 * time.Second
	pushBackoffMax = time.Hour
	// pushMaxAge fails a delivery still pending after the message stream's
	// retention: one offline principal can't keep a
	// row and a schedule forever. Push and pull alike.
	pushMaxAge = bus.MessagesMaxAge
	// pushBatch is how many due deliveries one round offers.
	pushBatch = 100
)

// The last_error_class values the emitter writes.
const (
	pushClassUnacked   = "unacked"   // pushMaxTries routed offers, none acked
	pushClassTransport = "transport" // the control plane didn't answer with an envelope
)

// Terminal offer reasons: the control plane will never route this offer,
// so the delivery fails at once with the reason as its class (visible to
// its recipient).
var pushTerminal = map[string]bool{"recipient": true, "workspace": true, "service": true}

// pushBackoff is the wait after the n-th unrouted offer (n from 1).
func pushBackoff(n int) time.Duration {
	d := pushBackoffMin
	for i := 1; i < n && d < pushBackoffMax; i++ {
		d *= 2
	}
	return min(d, pushBackoffMax)
}

// RunPush offers due push deliveries every interval until ctx ends. A 429
// pauses the whole round (it's the service's rate, not one delivery's).
func (s *Server) RunPush(ctx context.Context, o Offerer, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := s.pushRound(ctx, o, s.now()); err != nil && ctx.Err() == nil {
			s.log.Warn("push: round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pushRound expires old pending deliveries, then offers each due one once.
// It stops at a rate limit, leaving the rest due for the next round.
func (s *Server) pushRound(ctx context.Context, o Offerer, now time.Time) error {
	if n, err := s.store.ExpirePending(ctx, now.Add(-pushMaxAge), now); err != nil {
		return err
	} else if n > 0 {
		s.log.Info("push: expired pending deliveries", "count", n)
	}
	due, err := s.store.DuePushes(ctx, now, pushBatch)
	if err != nil {
		return err
	}
	for _, d := range due {
		if d.Attempts >= pushMaxTries {
			// Its last routed offer's ack window passed with no ack.
			if _, err := s.store.FailPush(ctx, d.ID, pushClassUnacked, now); err != nil {
				return err
			}
			continue
		}
		out, stop := s.offerOne(ctx, o, d, now)
		if stop {
			return nil
		}
		if _, err := s.store.RecordPush(ctx, d.ID, out, now); err != nil {
			return err
		}
	}
	return nil
}

// offerOne offers d and says what to record. stop is true at a rate limit:
// nothing is recorded and the round ends.
func (s *Server) offerOne(ctx context.Context, o Offerer, d store.PushDue, now time.Time) (out store.PushOutcome, stop bool) {
	res, err := o.Offer(ctx, vbcdx.PointerOffer{
		Org:       d.OrgID,
		Recipient: vbcdx.PointerRecipient{Kind: d.Recipient.Kind, ID: d.Recipient.ID},
		Item:      vbcdx.PointerItem{WS: d.WorkspaceID, MsgID: d.MessageID, Seq: d.Seq, DeliveryID: d.ID},
		Attempt:   d.Attempts + 1,
	})
	backoff := now.Add(pushBackoff(d.Offers + 1))
	switch {
	case errors.Is(err, vbcdx.ErrRateLimited):
		return store.PushOutcome{}, true
	case err != nil:
		s.log.Info("push: offer not answered", "delivery", d.ID, "err", err)
		return store.PushOutcome{Class: pushClassTransport, NextAt: backoff}, false
	case res.Routed > 0:
		return store.PushOutcome{Tried: true, NextAt: now.Add(pushAckWindow)}, false
	case pushTerminal[res.Reason]:
		return store.PushOutcome{Fail: true, Class: res.Reason}, false
	default:
		// no_stream, backpressure, or a reason this version doesn't know:
		// not this delivery's fault, so no try is counted.
		class := res.Reason
		if class == "" {
			class = "unrouted"
		}
		return store.PushOutcome{Class: class, NextAt: backoff}, false
	}
}
