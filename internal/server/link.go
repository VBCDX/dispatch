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
	"github.com/VBCDX/dispatch/internal/vbcdx"
)

// The control-plane-mode surface: what vbcdx-control
// forwards to, on the link listener only (vbcdx.Identity.ServerTLS lets only
// vbcdx-control's certificate in). Every request carries a Vbcdx-Assertion;
// who is asking and in which org and workspace come only from its claims,
// which vbcdx-control built from the same path. The path's {org} and {ws}
// route the request (the caller may have used a slug); they are never
// trusted.
//
// Every reply is the suite's op envelope, because vbcdx-control passes it
// to the CLI unchanged: {ok, op, changed, data, warnings}, or
// {ok: false, op, error: {code, exit, message, rule, request_id}}. A GET's
// fields come from a JSON body when there is one (the CLI sends them so,
// as for every core op), else from the query.

// LinkPrefix is the base `vbcdx-control services add dispatch --url` ends in.
const LinkPrefix = "/vbcdx/v1"

const (
	hdrAssertion = "Vbcdx-Assertion"
	hdrRequestID = "Vbcdx-Request-Id"
)

// The link's op ids, as vbcdx-ops names them.
const (
	opSend       = "dispatch.messages.send"
	opList       = "dispatch.messages.list"
	opDeliveries = "dispatch.deliveries.list"
	opAck        = "dispatch.deliveries.ack"
	opDelivGet   = "dispatch.delivery.get"
	opDelivSet   = "dispatch.delivery.set"
)

// linkErr is one envelope error: the code, its exit status and HTTP status.
type linkErr struct {
	status int
	code   string
	exit   int
	rule   string
	msg    string
}

func linkForbidden(rule string) linkErr {
	return linkErr{http.StatusForbidden, "forbidden", 7, rule, "refused by the " + rule}
}

func linkUsage(msg string) linkErr {
	return linkErr{http.StatusBadRequest, "usage", 2, "", msg}
}

var (
	linkUnavailable = linkErr{http.StatusServiceUnavailable, "unavailable", 9, "", "Dispatch could not store or read the messages; try again"}
	linkInternal    = linkErr{http.StatusInternalServerError, "internal", 6, "", "Dispatch hit an internal error"}
)

// writeEnvelope writes a success.
func writeEnvelope(w http.ResponseWriter, r *http.Request, status int, op string, changed bool, data any) {
	writeJSON(w, status, map[string]any{"ok": true, "op": op, "changed": changed, "data": data, "warnings": []string{}})
}

// writeLinkErr writes an envelope error, with the request id vbcdx-control gave.
func writeLinkErr(w http.ResponseWriter, r *http.Request, op string, e linkErr) {
	var rule, rid any
	if e.rule != "" {
		rule = e.rule
	}
	if v := r.Header.Get(hdrRequestID); v != "" {
		rid = v
	}
	writeJSON(w, e.status, map[string]any{"ok": false, "op": op, "error": map[string]any{
		"code": e.code, "exit": e.exit, "message": e.msg, "rule": rule, "request_id": rid,
	}})
}

// linkDefaultLimit is the page size when a list names none.
const linkDefaultLimit = 100

// LinkHandler serves the link: verifier checks each assertion, and refresh
// fetches the control plane's keys for an unknown kid.
func (s *Server) LinkHandler(v *vbcdx.Verifier, refresh vbcdx.RefreshFunc) http.Handler {
	l := &link{s: s, v: v, refresh: refresh}
	mux := http.NewServeMux()
	ws := LinkPrefix + "/orgs/{org}/workspaces/{ws}"
	mux.HandleFunc("POST "+ws+"/messages", l.send)
	mux.HandleFunc("GET "+ws+"/messages", l.list)
	mux.HandleFunc("GET "+ws+"/deliveries", l.deliveries)
	mux.HandleFunc("POST "+ws+"/deliveries/{delivery}/ack", l.ack)
	mux.HandleFunc("GET "+LinkPrefix+"/orgs/{org}/delivery", l.getDelivery)
	mux.HandleFunc("PUT "+LinkPrefix+"/orgs/{org}/delivery", l.setDelivery)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeLinkErr(w, r, "unknown", linkErr{http.StatusNotFound, "not_found", 8, "", "no such route on the Dispatch link"})
	})
	return mux
}

type link struct {
	s       *Server
	v       *vbcdx.Verifier
	refresh vbcdx.RefreshFunc
}

// linkCaller is who a verified request is from and where.
type linkCaller struct {
	claims vbcdx.Claims
	orgID  string
	wsID   string
}

// verifyAssertion checks the assertion, the part every link route shares. It
// writes the refusal and returns false when it fails. It does not look at the
// caller's kind: verify is the control plane's own routes, verifyMember a
// caller acting in a workspace.
func (l *link) verifyAssertion(w http.ResponseWriter, r *http.Request, op string) (vbcdx.Claims, bool) {
	c, err := l.v.Verify(r.Context(), r.Header.Get(hdrAssertion), l.s.now().Unix(), l.refresh)
	if err != nil {
		reason := "invalid"
		var ref vbcdx.Refused
		if errors.As(err, &ref) {
			reason = string(ref)
		}
		l.s.log.Info("link: assertion refused", "reason", reason, "path", r.URL.Path)
		if errors.Is(err, vbcdx.KeysUnavailable) {
			// The caller did nothing wrong: the control plane's keys
			// couldn't be fetched (r2 NIT 2).
			writeLinkErr(w, r, op, linkErr{http.StatusServiceUnavailable, "unavailable", 9, "",
				"the control plane's signing keys can't be fetched; try again"})
			return vbcdx.Claims{}, false
		}
		writeLinkErr(w, r, op, linkErr{http.StatusUnauthorized, "unauthenticated", 3, "assertion",
			"the request carries no valid Vbcdx-Assertion (" + reason + ")"})
		return vbcdx.Claims{}, false
	}
	return c, true
}

// verify checks the assertion and that the caller is a user. It is the gate for
// the routes the control plane makes for itself (the org delivery pointer),
// never for a workspace a caller acts in: those take authMember. It writes the
// refusal and returns false when it fails.
func (l *link) verify(w http.ResponseWriter, r *http.Request, op string) (vbcdx.Claims, bool) {
	c, ok := l.verifyAssertion(w, r, op)
	if !ok {
		return vbcdx.Claims{}, false
	}
	if c.Kind != "user" {
		// The control plane's own operations stay a person's; an agent's
		// workspace route is authMember's.
		writeLinkErr(w, r, op, linkForbidden("kind"))
		return vbcdx.Claims{}, false
	}
	return c, true
}

// verifyMember is the kind gate for a route a caller acts on in a workspace,
// read or write: an assertion from a user, or from an agent whose claims the
// control plane filled in. What it may then do is still the workspace claim's
// (authorize's membership and linked checks), so admitting the kind here is
// never wider than the control plane's claim.
func (l *link) verifyMember(w http.ResponseWriter, r *http.Request, op string) (vbcdx.Claims, bool) {
	c, ok := l.verifyAssertion(w, r, op)
	if !ok {
		return vbcdx.Claims{}, false
	}
	switch c.Kind {
	case "user", "agent":
		return c, true
	}
	writeLinkErr(w, r, op, linkForbidden("kind"))
	return vbcdx.Claims{}, false
}

// authOrg is auth for an org-scoped route: the assertion, and the caller a
// member of the org it names. No workspace is involved.
func (l *link) authOrg(w http.ResponseWriter, r *http.Request, op string) (linkCaller, bool) {
	c, ok := l.verify(w, r, op)
	if !ok {
		return linkCaller{}, false
	}
	switch {
	case c.Org == nil || !messaging.ValidID(c.Org.ID):
		writeLinkErr(w, r, op, linkForbidden("scope"))
		return linkCaller{}, false
	case c.Org.Role == nil:
		writeLinkErr(w, r, op, linkForbidden("membership"))
		return linkCaller{}, false
	}
	return linkCaller{claims: c, orgID: c.Org.ID}, true
}

// authMember is the gate for a workspace route, read or write: the assertion,
// then a kind that may act in a workspace. An agent that got this far still
// needs a workspace role and a linked workspace, from authorize, like a user.
func (l *link) authMember(w http.ResponseWriter, r *http.Request, op string) (linkCaller, bool) {
	c, ok := l.verifyMember(w, r, op)
	if !ok {
		return linkCaller{}, false
	}
	return l.authorize(w, r, op, c)
}

// authorize applies the workspace scope every link write and read shares: the
// workspace claim is present, the caller is a member of it, its ids are valid
// and the workspace is linked.
func (l *link) authorize(w http.ResponseWriter, r *http.Request, op string, c vbcdx.Claims) (linkCaller, bool) {
	switch {
	case c.Org == nil || c.Ws == nil:
		writeLinkErr(w, r, op, linkForbidden("scope"))
		return linkCaller{}, false
	case c.Ws.Role == nil:
		writeLinkErr(w, r, op, linkForbidden("membership"))
		return linkCaller{}, false
	// ValidID refuses an empty id too.
	case !messaging.ValidID(c.Org.ID) || !messaging.ValidID(c.Ws.ID):
		writeLinkErr(w, r, op, linkForbidden("scope"))
		return linkCaller{}, false
	}
	err := l.s.store.EnsureLinkedWorkspace(r.Context(), c.Org.ID, c.Ws.ID, l.s.now())
	switch {
	case errors.Is(err, store.ErrNotLinked):
		writeLinkErr(w, r, op, linkForbidden("linked"))
		return linkCaller{}, false
	case err != nil:
		l.s.log.Error("link: linked workspace", "err", err)
		writeLinkErr(w, r, op, linkInternal)
		return linkCaller{}, false
	}
	return linkCaller{claims: c, orgID: c.Org.ID, wsID: c.Ws.ID}, true
}

// POST …/messages: {body, thread_id?, payload?} → 201, data {message, seq}.
func (l *link) send(w http.ResponseWriter, r *http.Request) {
	c, ok := l.authMember(w, r, opSend)
	if !ok {
		return
	}
	var in sendIn
	if err := readJSONMax(w, r, &in, agentMaxHTTPBody); err != nil {
		writeLinkErr(w, r, opSend, linkUsage(err.Error()))
		return
	}
	// Claims carry no display name yet: the label is the caller's id. The
	// author is the caller as the control plane asserted it - an agent's
	// message is an agent's, never a person's row.
	author := messaging.Author{Kind: c.claims.Kind, ID: c.claims.Sub, Label: c.claims.Sub}
	m, err := newSend(c.orgID, c.wsID, author, in, l.s.now())
	if err != nil {
		writeLinkErr(w, r, opSend, linkUsage(err.Error()))
		return
	}
	seq, err := l.s.publishMessage(r.Context(), &m)
	switch {
	case errors.Is(err, messaging.ErrThreadNotFound):
		writeLinkErr(w, r, opSend, linkErr{http.StatusNotFound, "not_found", 8, "", err.Error()})
		return
	case errors.Is(err, messaging.ErrThreadNotRoot), errors.Is(err, messaging.ErrReplyTo):
		writeLinkErr(w, r, opSend, linkUsage(err.Error()))
		return
	}
	if err != nil {
		l.s.log.Error("link: publish failed", "err", err)
		writeLinkErr(w, r, opSend, linkUnavailable)
		return
	}
	// Who sent it, from the verified claims, for the audit trail (r2 NIT 6).
	var peer any
	if c.claims.LocalPeer != nil {
		peer = *c.claims.LocalPeer
	}
	l.s.log.Info("link: message sent", "message", m.ID, "seq", seq, "workspace", c.wsID,
		"user", c.claims.Sub, "sidecar", c.claims.Sidecar, "session", c.claims.Session, "local_peer", peer)
	writeEnvelope(w, r, http.StatusCreated, opSend, true, map[string]any{"message": m, "seq": seq})
}

// listIn is a list's cursor and page size, from a JSON body (as the CLI
// sends a GET's fields) or the query.
type listIn struct {
	After *uint64 `json:"after"`
	Limit *int    `json:"limit"`
	// ToMe keeps only the messages addressed to the caller.
	ToMe bool `json:"to_me"`
	// ID asks for that one message, if the caller may read it.
	ID string `json:"id"`
}

const listBodyShape = "the body must be {after?, limit?, to_me?, id?}: after a stream sequence (a whole number), limit 1 to "

// listArgs reads listIn: the body when it has one, else the query.
func listArgs(r *http.Request) (listIn, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, agentMaxHTTPBody))
	if err != nil {
		return listIn{}, errors.New("the request body is too large")
	}
	var in listIn
	if len(bytes.TrimSpace(raw)) > 0 {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		// One JSON object and nothing after it (r2 NIT 4).
		if err := d.Decode(&in); err != nil || d.Decode(&struct{}{}) != io.EOF {
			return listIn{}, errors.New(listBodyShape + strconv.Itoa(messaging.MaxHistory))
		}
		return in, checkAfter(in)
	}
	q := r.URL.Query()
	if v := q.Get("after"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return listIn{}, errors.New("after must be a stream sequence (a whole number)")
		}
		in.After = &n
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return listIn{}, errors.New("limit must be 1 to " + strconv.Itoa(messaging.MaxHistory))
		}
		in.Limit = &n
	}
	switch v := q.Get("to"); v {
	case "":
	case "me":
		in.ToMe = true
	default:
		return listIn{}, errors.New("to must be me")
	}
	in.ID = q.Get("id")
	return in, checkAfter(in)
}

// checkAfter refuses the largest sequence: the stream read starts at
// after+1, which would wrap (r2 NIT 1).
func checkAfter(in listIn) error {
	if in.After != nil && *in.After == math.MaxUint64 {
		return errors.New("after must be below 18446744073709551615")
	}
	return nil
}

// GET …/messages (body or query: after, limit, to=me, id): the workspace's
// messages the caller may read after the cursor, oldest first, and the
// cursor for the next call. to=me keeps those addressed to the caller; id
// asks for one message, and one the caller may not read is the same 404
// as one that doesn't exist.
func (l *link) list(w http.ResponseWriter, r *http.Request) {
	c, ok := l.authMember(w, r, opList)
	if !ok {
		return
	}
	in, err := listArgs(r)
	if err != nil {
		writeLinkErr(w, r, opList, linkUsage(err.Error()))
		return
	}
	if in.ID != "" {
		l.getOne(w, r, c, in.ID)
		return
	}
	var after uint64
	if in.After != nil {
		after = *in.After
	}
	limit := linkDefaultLimit
	if in.Limit != nil {
		if *in.Limit < 1 || *in.Limit > messaging.MaxHistory {
			writeLinkErr(w, r, opList, linkUsage("limit must be 1 to "+strconv.Itoa(messaging.MaxHistory)))
			return
		}
		limit = *in.Limit
	}
	got, err := l.s.hub.History(r.Context(), c.wsID, after, limit)
	if err != nil {
		l.s.log.Error("link: history failed", "err", err)
		writeLinkErr(w, r, opList, linkUnavailable)
		return
	}
	type item struct {
		Seq     uint64            `json:"seq"`
		Message messaging.Message `json:"message"`
	}
	items := make([]item, 0, len(got))
	next := after
	for _, g := range got {
		next = g.Seq
		if g.Message.OrgID != c.orgID {
			continue // never another org's, even under a shared workspace id
		}
		if !g.Message.VisibleTo(c.claims.Kind, c.claims.Sub) || (in.ToMe && !addressedTo(g.Message, c.claims.Kind, c.claims.Sub)) {
			continue
		}
		items = append(items, item{Seq: g.Seq, Message: g.Message})
	}
	writeEnvelope(w, r, http.StatusOK, opList, false, map[string]any{"items": items, "next": next})
}

// addressedTo reports whether m's to list names kind/id.
func addressedTo(m messaging.Message, kind, id string) bool {
	return slices.Contains(m.To, messaging.Recipient{Kind: kind, ID: id})
}

// errNoMessage is the one answer for a message that isn't there and one
// the caller may not read, so the reply never tells them apart.
var errNoMessage = linkErr{http.StatusNotFound, "not_found", 8, "", "no such message"}

// getOne answers list?id=: that message as a one-item page, or
// errNoMessage. It reads the stream (the message's own subject).
func (l *link) getOne(w http.ResponseWriter, r *http.Request, c linkCaller, id string) {
	m, found, err := l.s.hub.Lookup(r.Context(), c.orgID, c.wsID, id)
	if err != nil {
		l.s.log.Error("link: lookup failed", "err", err)
		writeLinkErr(w, r, opList, linkUnavailable)
		return
	}
	if !found || !m.VisibleTo(c.claims.Kind, c.claims.Sub) {
		writeLinkErr(w, r, opList, errNoMessage)
		return
	}
	writeEnvelope(w, r, http.StatusOK, opList, false, map[string]any{"items": []map[string]any{{"message": m}}})
}
