package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"

	"github.com/VBCDX/dispatch/internal/messaging"
	"github.com/VBCDX/dispatch/internal/store"
)

// deliveryItem is a delivery as the link hands it out: the pointer only
// (C-M4), never the message's body, author or payload. The recipient
// reads the message itself with messages?id=.
type deliveryItem struct {
	DeliveryID string `json:"delivery_id"`
	MessageID  string `json:"msg_id"`
	Seq        uint64 `json:"seq"`
	State      string `json:"state"`
}

// deliveriesIn is a deliveries list's fields, from a JSON body (as the CLI
// sends a GET's fields) or the query, like listIn.
type deliveriesIn struct {
	State *string `json:"state"`
	After *uint64 `json:"after"`
	Limit *int    `json:"limit"`
}

// deliveryArgs reads a deliveries list's filter: the body when it has one
// (one object, no unknown field), else the query. Both forms get the same
// checks.
func deliveryArgs(r *http.Request) (store.DeliveryFilter, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, agentMaxHTTPBody))
	if err != nil {
		return store.DeliveryFilter{}, errors.New("the request body is too large")
	}
	var in deliveriesIn
	if len(bytes.TrimSpace(raw)) > 0 {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&in); err != nil || d.Decode(&struct{}{}) != io.EOF {
			return store.DeliveryFilter{}, errors.New("the body must be {state?, after?, limit?}: state pending, acked or failed; after a stream sequence; limit 1 to " + strconv.Itoa(messaging.MaxHistory))
		}
	} else {
		q := r.URL.Query()
		if v := q.Get("state"); v != "" {
			in.State = &v
		}
		if v := q.Get("after"); v != "" {
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return store.DeliveryFilter{}, errAfter
			}
			in.After = &n
		}
		if v := q.Get("limit"); v != "" {
			// A non-number parses as 0 (or saturates past MaxHistory), and
			// the range check below refuses it.
			n, _ := strconv.Atoi(v)
			in.Limit = &n
		}
	}
	f := store.DeliveryFilter{State: "pending", Limit: linkDefaultLimit}
	if in.State != nil {
		if !slices.Contains(store.DeliveryStates, *in.State) {
			return store.DeliveryFilter{}, errors.New("state must be pending, acked or failed")
		}
		f.State = *in.State
	}
	if in.After != nil {
		if *in.After > math.MaxInt64 {
			return store.DeliveryFilter{}, errAfter // the store keeps seqs as int64
		}
		f.After = *in.After
	}
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > messaging.MaxHistory {
			return store.DeliveryFilter{}, errLimit
		}
		f.Limit = *in.Limit
	}
	return f, nil
}

var (
	errAfter = errors.New("after must be a stream sequence (a whole number below 2^63)")
	errLimit = errors.New("limit must be 1 to " + strconv.Itoa(messaging.MaxHistory))
)

// GET …/deliveries (body or query: state, after, limit): the caller's own
// deliveries in this workspace, oldest first, and the cursor for the next
// call. state is pending (the default), acked or failed.
func (l *link) deliveries(w http.ResponseWriter, r *http.Request) {
	c, ok := l.authMember(w, r, opDeliveries)
	if !ok {
		return
	}
	f, err := deliveryArgs(r)
	if err != nil {
		writeLinkErr(w, r, opDeliveries, linkUsage(err.Error()))
		return
	}
	got, err := l.s.store.ListDeliveries(r.Context(), c.orgID, c.wsID, store.Recipient{Kind: c.claims.Kind, ID: c.claims.Sub}, f)
	if err != nil {
		l.s.log.Error("link: list deliveries failed", "err", err)
		writeLinkErr(w, r, opDeliveries, linkUnavailable)
		return
	}
	items := make([]deliveryItem, 0, len(got))
	next := f.After
	for _, d := range got {
		items = append(items, deliveryItem{DeliveryID: d.ID, MessageID: d.MessageID, Seq: d.Seq, State: d.State})
		next = d.Seq
	}
	writeEnvelope(w, r, http.StatusOK, opDeliveries, false, map[string]any{"items": items, "next": next})
}

// errNoDelivery is the one answer for a delivery that isn't there and one
// that is someone else's.
var errNoDelivery = linkErr{http.StatusNotFound, "not_found", 8, "", "no such delivery"}

// POST …/deliveries/{delivery}/ack (query via: pull, the default, or
// push; a body is not read): the caller acks its own delivery. Acking
// twice is no change.
func (l *link) ack(w http.ResponseWriter, r *http.Request) {
	c, ok := l.authMember(w, r, opAck)
	if !ok {
		return
	}
	id := r.PathValue("delivery")
	via := r.URL.Query().Get("via")
	switch via {
	case "":
		via = "pull"
	case "pull", "push":
	default:
		writeLinkErr(w, r, opAck, linkUsage("via must be pull or push"))
		return
	}
	if !messaging.ValidID(id) {
		writeLinkErr(w, r, opAck, errNoDelivery)
		return
	}
	d, changed, err := l.s.store.AckDelivery(r.Context(), c.orgID, c.wsID, store.Recipient{Kind: c.claims.Kind, ID: c.claims.Sub}, id, via, l.s.now())
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeLinkErr(w, r, opAck, errNoDelivery)
		return
	case err != nil:
		l.s.log.Error("link: ack delivery failed", "err", err)
		writeLinkErr(w, r, opAck, linkUnavailable)
		return
	}
	writeEnvelope(w, r, http.StatusOK, opAck, changed, map[string]any{
		"delivery": deliveryItem{DeliveryID: d.ID, MessageID: d.MessageID, Seq: d.Seq, State: d.State},
	})
}
