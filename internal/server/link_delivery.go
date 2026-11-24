package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/VBCDX/dispatch/internal/messaging"
	"github.com/VBCDX/dispatch/internal/store"
)

// A principal's delivery setting: push or pull. It only
// switches how that principal's own deliveries wake it; it can't name or
// move anyone else's.

// deliveryIn is GET/PUT orgs/{org}/delivery's body: the setting (PUT only)
// and, optionally, whose. No principal means the caller's own.
type deliveryIn struct {
	Delivery  *string              `json:"delivery"`
	Principal *messaging.Recipient `json:"principal"`
}

// orgAdmin reports whether the caller may set another principal's
// delivery: an org Owner or userAdmin (core store.rs Role).
func orgAdmin(c linkCaller) bool {
	r := c.claims.Org.Role
	return r != nil && (*r == "Owner" || *r == "userAdmin")
}

// deliveryArgsIn reads the body (one object, no unknown field) or, for a
// GET with none, ?principal=kind:id.
func deliveryArgsIn(r *http.Request) (deliveryIn, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, agentMaxHTTPBody))
	if err != nil {
		return deliveryIn{}, errors.New("the request body is too large")
	}
	var in deliveryIn
	if len(bytes.TrimSpace(raw)) > 0 {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&in); err != nil || d.Decode(&struct{}{}) != io.EOF {
			return deliveryIn{}, errors.New(`the body must be {"delivery"?: "push"|"pull", "principal"?: {"kind": "user"|"agent", "id": <id>}}`)
		}
		return in, nil
	}
	if v := r.URL.Query().Get("principal"); v != "" {
		kind, id, _ := strings.Cut(v, ":")
		in.Principal = &messaging.Recipient{Kind: kind, ID: id}
	}
	return in, nil
}

// whose resolves the principal a delivery request is about: the caller,
// or another one only for an org admin. It writes the refusal and returns
// false when the caller may not.
func (l *link) whose(w http.ResponseWriter, r *http.Request, op string, c linkCaller, p *messaging.Recipient) (store.Recipient, bool) {
	self := store.Recipient{Kind: c.claims.Kind, ID: c.claims.Sub}
	if p == nil || *p == self {
		return self, true
	}
	if (p.Kind != "user" && p.Kind != "agent") || !messaging.ValidID(p.ID) {
		writeLinkErr(w, r, op, linkUsage(`principal must be {"kind": "user"|"agent", "id": <id>}`))
		return store.Recipient{}, false
	}
	if !orgAdmin(c) {
		writeLinkErr(w, r, op, linkForbidden("admin"))
		return store.Recipient{}, false
	}
	return *p, true
}

// GET orgs/{org}/delivery (body or ?principal=kind:id): a principal's
// delivery setting, push unless set to pull.
func (l *link) getDelivery(w http.ResponseWriter, r *http.Request) {
	c, ok := l.authOrg(w, r, opDelivGet)
	if !ok {
		return
	}
	in, err := deliveryArgsIn(r)
	if err != nil || in.Delivery != nil {
		msg := "a GET takes only principal"
		if err != nil {
			msg = err.Error()
		}
		writeLinkErr(w, r, opDelivGet, linkUsage(msg))
		return
	}
	p, ok := l.whose(w, r, opDelivGet, c, in.Principal)
	if !ok {
		return
	}
	d, err := l.s.store.DeliverySetting(r.Context(), c.orgID, p)
	if err != nil {
		l.s.log.Error("link: delivery setting", "err", err)
		writeLinkErr(w, r, opDelivGet, linkUnavailable)
		return
	}
	writeEnvelope(w, r, http.StatusOK, opDelivGet, false, map[string]any{"principal": p, "delivery": d})
}

// PUT orgs/{org}/delivery {"delivery": "push"|"pull", "principal"?}: set a
// principal's delivery setting. Setting it twice is no change.
func (l *link) setDelivery(w http.ResponseWriter, r *http.Request) {
	c, ok := l.authOrg(w, r, opDelivSet)
	if !ok {
		return
	}
	in, err := deliveryArgsIn(r)
	if err != nil {
		writeLinkErr(w, r, opDelivSet, linkUsage(err.Error()))
		return
	}
	if in.Delivery == nil || (*in.Delivery != store.DeliveryPush && *in.Delivery != store.DeliveryPull) {
		writeLinkErr(w, r, opDelivSet, linkUsage(`delivery must be "push" or "pull"`))
		return
	}
	p, ok := l.whose(w, r, opDelivSet, c, in.Principal)
	if !ok {
		return
	}
	changed, err := l.s.store.SetDeliverySetting(r.Context(), c.orgID, p, *in.Delivery, c.claims.Sub, l.s.now())
	if err != nil {
		l.s.log.Error("link: set delivery setting", "err", err)
		writeLinkErr(w, r, opDelivSet, linkUnavailable)
		return
	}
	writeEnvelope(w, r, http.StatusOK, opDelivSet, changed, map[string]any{"principal": p, "delivery": *in.Delivery})
}
