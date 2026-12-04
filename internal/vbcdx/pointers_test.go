package vbcdx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// A pointer offer goes on the service certificate, as exactly the fields
// core's offer route takes, and every kind of answer is read as it is.
func TestPointerClient(t *testing.T) {
	p, other := newPKI(t, "control"), newPKI(t, "other")
	id := p.service()
	var (
		status  int
		reply   string
		gotBody map[string]any
		sawCert string
		hits    atomic.Int64
	)
	mk := func(pki *testPKI) *httptest.Server {
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Method != http.MethodPost || r.URL.Path != "/control/v1/pointers" || r.Header.Get("Content-Type") != "application/json" {
				http.Error(w, "wrong route", http.StatusTeapot)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			gotBody = nil
			_ = json.Unmarshal(raw, &gotBody)
			sawCert = ""
			if len(r.TLS.PeerCertificates) > 0 && len(r.TLS.PeerCertificates[0].URIs) == 1 {
				sawCert = r.TLS.PeerCertificates[0].URIs[0].String()
			}
			if status == http.StatusFound {
				http.Redirect(w, r, "https://elsewhere.invalid/control/v1/pointers", http.StatusFound)
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(reply))
		}))
		cp := x509.NewCertPool()
		cp.AddCert(p.ca)
		s.TLS = &tls.Config{Certificates: []tls.Certificate{pki.client(nil, x509.ExtKeyUsageServerAuth)},
			ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: cp, MinVersion: tls.VersionTLS13}
		s.EnableHTTP2 = true
		s.StartTLS()
		t.Cleanup(s.Close)
		return s
	}
	srv := mk(p)
	u, _ := url.Parse(srv.URL)
	c := id.NewPointerClient(u)
	offer := PointerOffer{
		Org:       "org_1",
		Recipient: PointerRecipient{Kind: "user", ID: "usr_bob"},
		Item:      PointerItem{WS: "ws_1", MsgID: "msg_1", Seq: 42, DeliveryID: "dlv_1"},
		Attempt:   1,
	}

	status, reply = 200, `{"ok":true,"op":"control.pointers.offer","changed":false,"data":{"routed":2,"streams":3},"warnings":[]}`
	res, err := c.Offer(context.Background(), offer)
	if err != nil || res.Routed != 2 || res.Streams != 3 || res.Reason != "" {
		t.Fatalf("routed: %+v %v", res, err)
	}
	if sawCert != ServiceURI {
		t.Fatalf("the offer went on %q, want the service certificate", sawCert)
	}
	want := `{"attempt":1,"item":{"delivery_id":"dlv_1","msg_id":"msg_1","seq":42,"ws":"ws_1"},"org":"org_1","recipient":{"id":"usr_bob","kind":"user"}}`
	if b, _ := json.Marshal(gotBody); string(b) != want {
		t.Fatalf("the offer body = %s, want exactly %s", b, want)
	}

	status, reply = 200, `{"ok":true,"data":{"routed":0,"streams":0,"reason":"no_stream"}}`
	if res, err := c.Offer(context.Background(), offer); err != nil || res.Routed != 0 || res.Reason != "no_stream" {
		t.Fatalf("not routed: %+v %v", res, err)
	}

	for name, row := range map[string]struct {
		status  int
		reply   string
		limited bool
	}{
		"rate limited":            {http.StatusTooManyRequests, `{"ok":false}`, true},
		"a server error":          {http.StatusInternalServerError, `{"ok":false}`, false},
		"a usage refusal":         {http.StatusBadRequest, `{"ok":false}`, false},
		"an ok envelope on a 500": {http.StatusInternalServerError, `{"ok":true,"data":{"routed":1}}`, false},
		"a redirect":              {http.StatusFound, ``, false},
		"not an envelope":         {http.StatusOK, `routed`, false},
		"an error envelope":       {http.StatusOK, `{"ok":false,"data":{"routed":1}}`, false},
		"no data":                 {http.StatusOK, `{"ok":true}`, false},
		"too large":               {http.StatusOK, `{"ok":true,"data":{"routed":1},"pad":"` + strings.Repeat("x", MaxOfferReply) + `"}`, false},
	} {
		status, reply = row.status, row.reply
		_, err := c.Offer(context.Background(), offer)
		if err == nil || errors.Is(err, ErrRateLimited) != row.limited {
			t.Errorf("%s: err %v, want an error (rate limited: %v)", name, err, row.limited)
		}
	}

	// A control plane the control CA didn't sign gets nothing.
	before := hits.Load()
	bad := mk(other)
	bu, _ := url.Parse(bad.URL)
	if _, err := id.NewPointerClient(bu).Offer(context.Background(), offer); err == nil {
		t.Fatal("an offer went to an untrusted control plane")
	}
	if hits.Load() != before {
		t.Fatal("the untrusted server saw a request")
	}
	// A cancelled context sends nothing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Offer(ctx, offer); err == nil {
		t.Fatal("a cancelled offer succeeded")
	}
}

// Offer discards its json.Marshal error because there is no offer it can
// refuse: every field of a PointerOffer, through the structs it holds, is a
// string, a uint64 or an int. This test is why that stays true — a field of
// any other type fails here, where the discarded error would otherwise come
// back as an empty request body and a control-plane refusal that says nothing
// about the offer.
func TestPointerOfferOnlyCarriesTypesJSONAlwaysEncodes(t *testing.T) {
	var walk func(path string, typ reflect.Type)
	walk = func(path string, typ reflect.Type) {
		t.Helper()
		switch typ.Kind() {
		case reflect.String, reflect.Uint64, reflect.Int:
			return
		case reflect.Struct:
			for i := 0; i < typ.NumField(); i++ {
				f := typ.Field(i)
				// encoding/json omits an unexported field, so only an
				// exported one can change the body.
				if !f.IsExported() {
					continue
				}
				walk(path+"."+f.Name, f.Type)
			}
			return
		default:
			t.Fatalf("%s is a %s, and Offer discards its marshal error only because every field is a string, a uint64 or an int. If a %s is always encodable, widen this test in the same change; if it is not, Offer has to return the error again.",
				path, typ, typ)
		}
	}
	walk("PointerOffer", reflect.TypeOf(PointerOffer{}))
}
