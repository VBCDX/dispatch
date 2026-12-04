package vbcdx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// PointerRecipient is who a pointer is for.
type PointerRecipient struct {
	Kind string `json:"kind"` // user or agent
	ID   string `json:"id"`
}

// PointerItem is the pointer itself: where the delivery is, never what the
// message says (core push.rs: an offer with any other field is refused).
type PointerItem struct {
	WS         string `json:"ws"`
	MsgID      string `json:"msg_id"`
	Seq        uint64 `json:"seq"`
	DeliveryID string `json:"delivery_id"`
}

// PointerOffer is one POST /control/v1/pointers body. Attempt starts at 1.
type PointerOffer struct {
	Org       string           `json:"org"`
	Recipient PointerRecipient `json:"recipient"`
	Item      PointerItem      `json:"item"`
	Attempt   int              `json:"attempt"`
}

// OfferResult is the control plane's answer to an offer: how many streams
// got it, and why none did when Routed is 0 (no_stream, backpressure,
// recipient, workspace or service).
type OfferResult struct {
	Routed  int    `json:"routed"`
	Streams int    `json:"streams"`
	Reason  string `json:"reason"`
}

// ErrRateLimited: the control plane refused the offer for this service's
// offer rate (429). Offer again later; it isn't the delivery's fault.
var ErrRateLimited = errors.New("the control plane is rate-limiting this service's offers")

// MaxOfferReply is the largest offer reply read.
const MaxOfferReply = 16 << 10

// PointerClient offers pointers to the control plane's tunnel listener.
type PointerClient struct {
	url    string
	client *http.Client
}

// NewPointerClient is a client for POST /control/v1/pointers at control
// (https://host:port), on the service certificate.
func (id *Identity) NewPointerClient(control *url.URL) *PointerClient {
	return &PointerClient{url: control.String() + "/control/v1/pointers", client: id.controlClient()}
}

// Offer sends one offer. An error is the control plane not answering with
// an envelope (a transport error, a 3xx or 5xx, an over-long or malformed
// reply) or ErrRateLimited; a refused offer it did answer is an
// OfferResult with Routed 0 and a Reason.
func (p *PointerClient) Offer(ctx context.Context, o PointerOffer) (OfferResult, error) {
	// Every field of a PointerOffer is a string, a uint64 or an int, which
	// encoding/json always encodes: there is no offer it can refuse, so the
	// error is discarded rather than returned (docs/coverage-arms.tsv).
	body, _ := json.Marshal(o)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return OfferResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := p.client.Do(req)
	if err != nil {
		return OfferResult{}, err
	}
	defer res.Body.Close()
	// Read at most MaxOfferReply: a longer reply is cut short, so it isn't
	// an envelope and is refused below.
	raw, err := io.ReadAll(io.LimitReader(res.Body, MaxOfferReply))
	if err != nil {
		return OfferResult{}, err
	}
	if res.StatusCode == http.StatusTooManyRequests {
		return OfferResult{}, ErrRateLimited
	}
	if res.StatusCode != http.StatusOK {
		return OfferResult{}, fmt.Errorf("the control plane answered %d to an offer", res.StatusCode)
	}
	var env struct {
		OK   bool         `json:"ok"`
		Data *OfferResult `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK || env.Data == nil {
		return OfferResult{}, errors.New("the offer reply is not a control plane envelope")
	}
	return *env.Data, nil
}
