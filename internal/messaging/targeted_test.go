package messaging

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

func TestSetTo(t *testing.T) {
	u := func(id string) Recipient { return Recipient{Kind: "user", ID: id} }
	many := make([]Recipient, MaxRecipients+1)
	for i := range many {
		many[i] = u(fmt.Sprint("u_", i))
	}
	for name, tc := range map[string]struct {
		in   []Recipient
		want []Recipient
		err  error
	}{
		"nil leaves it open":   {nil, nil, nil},
		"one user":             {[]Recipient{u("u_a")}, []Recipient{u("u_a")}, nil},
		"an agent":             {[]Recipient{{Kind: "agent", ID: "ag_1"}}, []Recipient{{Kind: "agent", ID: "ag_1"}}, nil},
		"duplicates dropped":   {[]Recipient{u("u_a"), u("u_b"), u("u_a")}, []Recipient{u("u_a"), u("u_b")}, nil},
		"same id, other kind":  {[]Recipient{u("x1"), {Kind: "agent", ID: "x1"}}, []Recipient{u("x1"), {Kind: "agent", ID: "x1"}}, nil},
		"exactly the cap":      {many[:MaxRecipients], many[:MaxRecipients], nil},
		"the cap + duplicates": {append(many[:MaxRecipients:MaxRecipients], many[0]), many[:MaxRecipients], nil},
		"empty":                {[]Recipient{}, nil, ErrRecipients},
		"over the cap":         {many, nil, ErrRecipients},
		"a listener":           {[]Recipient{{Kind: "listener", ID: "lsn_1"}}, nil, ErrRecipients},
		"no kind":              {[]Recipient{{ID: "u_a"}}, nil, ErrRecipients},
		"a bad id":             {[]Recipient{u("u a")}, nil, ErrRecipients},
		"an empty id":          {[]Recipient{u("")}, nil, ErrRecipients},
		"one bad among good":   {[]Recipient{u("u_a"), u("u.b")}, nil, ErrRecipients},
	} {
		var m Message
		err := m.SetTo(tc.in)
		if !errors.Is(err, tc.err) || !reflect.DeepEqual(m.To, tc.want) {
			t.Errorf("%s: To %v, err %v; want %v, %v", name, m.To, err, tc.want, tc.err)
		}
	}
}

func TestVisibleTo(t *testing.T) {
	open := Message{Author: Author{Kind: "user", ID: "u_a"}}
	targeted := Message{Author: Author{Kind: "user", ID: "u_a"}, To: []Recipient{{Kind: "user", ID: "u_b"}, {Kind: "agent", ID: "ag_c"}}}
	nobody := Message{Author: Author{Kind: "user", ID: "u_a"}, To: []Recipient{}}
	for _, row := range []struct {
		m        Message
		kind, id string
		want     bool
	}{
		{open, "user", "u_z", true},
		{open, "agent", "ag_z", true},
		{targeted, "user", "u_a", true},   // its author
		{targeted, "user", "u_b", true},   // a recipient
		{targeted, "agent", "ag_c", true}, // an agent recipient
		{targeted, "user", "u_z", false},  // another member
		{targeted, "agent", "u_b", false}, // the kind counts
		{targeted, "user", "ag_c", false}, // both ways
		{targeted, "agent", "u_a", false}, // the author's kind counts too
		{nobody, "user", "u_a", true},     // targeted at nobody: its author only
		{nobody, "user", "u_b", false},
	} {
		if got := row.m.VisibleTo(row.kind, row.id); got != row.want {
			t.Errorf("%v.VisibleTo(%s, %s) = %v, want %v", row.m.To, row.kind, row.id, got, row.want)
		}
	}
}

// A feed delivers only what its reader may read: a targeted message for
// someone else is skipped (and never pending), an unreadable frame is
// skipped, and onAck says which acks were of targeted messages.
func TestFeedDeliversOnlyWhatItsReaderMayRead(t *testing.T) {
	h := newHub(t)
	ctx, cancel := testCtx(t)
	defer cancel()
	me := Recipient{Kind: "agent", ID: "ag_me"}
	send := func(body string, to []Recipient) uint64 {
		t.Helper()
		m, err := NewMessage("org_1", "ws_a", Author{Kind: "agent", ID: "ag_1", Label: "a"}, body, nil, "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := m.SetTo(to); err != nil {
			t.Fatal(err)
		}
		seq, _, err := h.Publish(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	got := make(chan uint64, 10)
	acks := make(chan uint64, 10)
	f, err := h.Subscribe(ctx, "wm_t", "ws_a", time.Now().Add(-time.Minute), me,
		func(seq uint64, _ []byte) { got <- seq },
		func(seq uint64) { acks <- seq })
	if err != nil {
		t.Fatal(err)
	}
	defer f.Stop()

	other := send("for someone else", []Recipient{{Kind: "agent", ID: "ag_other"}})
	// A frame on the workspace's subject that isn't a message at all.
	if _, err := h.js.PublishMsg(ctx, &nats.Msg{Subject: Subject("ws_a", "msg_junk"), Data: []byte("not json")}); err != nil {
		t.Fatal(err)
	}
	mine := send("for me", []Recipient{me})
	open := send("for all", nil)
	for _, want := range []uint64{mine, open} {
		select {
		case seq := <-got:
			if seq != want {
				t.Fatalf("delivered %d, want %d (skipped: %d and the junk frame)", seq, want, other)
			}
		case <-ctx.Done():
			t.Fatalf("seq %d never delivered: %v", want, ctx.Err())
		}
	}
	if f.Ack(other) {
		t.Fatal("a skipped message was left pending")
	}
	// Acking the targeted one alone announces nothing; acking the open one
	// announces it.
	if !f.Ack(mine) || !f.Ack(open) {
		t.Fatal("ack refused")
	}
	select {
	case a := <-acks:
		if a != open {
			t.Fatalf("onAck(%d), want only %d (never the targeted %d)", a, open, mine)
		}
	case <-ctx.Done():
		t.Fatalf("onAck(%d) never arrived: %v", open, ctx.Err())
	}
}

// Messages a reader doesn't get never fill its ack window: with a window of 4, five targeted-to-others messages in a row and
// then one for it still arrive, and a skipped message is never acked past
// a delivered one the agent hasn't acked yet.
func TestSkippedMessagesNeverStallTheFeed(t *testing.T) {
	h := newHub(t)
	h.maxAckPending = 4
	ctx, cancel := testCtx(t)
	defer cancel()
	me := Recipient{Kind: "agent", ID: "ag_me"}
	send := func(to []Recipient) uint64 {
		t.Helper()
		m, err := NewMessage("org_1", "ws_s", Author{Kind: "agent", ID: "ag_1", Label: "a"}, "x", nil, "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := m.SetTo(to); err != nil {
			t.Fatal(err)
		}
		seq, _, err := h.Publish(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	others := []Recipient{{Kind: "agent", ID: "ag_other"}}
	got := make(chan uint64, 10)
	f, err := h.Subscribe(ctx, "wm_s", "ws_s", time.Now().Add(-time.Minute), me, func(seq uint64, _ []byte) { got <- seq }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Stop()
	recv := func(want uint64) {
		t.Helper()
		select {
		case seq := <-got:
			if seq != want {
				t.Fatalf("delivered %d, want %d", seq, want)
			}
		case <-ctx.Done():
			t.Fatalf("seq %d never delivered: the feed stalled: %v", want, ctx.Err())
		}
	}
	for range 5 {
		send(others)
	}
	v1 := send(nil)
	recv(v1)

	// v1 stays unacked; five more skipped ones fill the window behind it.
	for range 5 {
		send(others)
	}
	v2 := send(nil)
	time.Sleep(300 * time.Millisecond)
	if floor := h.AckFloors(ctx, []string{"wm_s"})["wm_s"]; floor >= v1 {
		t.Fatalf("the floor %d passed v1 %d before the agent acked it", floor, v1)
	}
	select {
	case seq := <-got:
		t.Fatalf("delivered %d with the window full", seq)
	default:
	}
	// The agent acks v1: the skipped ones behind it are acked too, and v2
	// arrives.
	if !f.Ack(v1) {
		t.Fatal("ack refused")
	}
	recv(v2)

	// Unreadable frames are skipped and acked the same way.
	if !f.Ack(v2) {
		t.Fatal("ack refused")
	}
	for i := range 5 {
		if _, err := h.js.PublishMsg(ctx, &nats.Msg{Subject: Subject("ws_s", fmt.Sprint("msg_junk", i)), Data: []byte("not json")}); err != nil {
			t.Fatal(err)
		}
	}
	recv(send(nil))
}

// A cumulative ack announces the highest workspace-wide message it covered,
// never a targeted one. U = workspace-wide, T =
// targeted at the reader; each row acks in order and lists what onAck
// says after each ack (0 = nothing).
func TestCumulativeAckAnnouncesTheHighestUntargeted(t *testing.T) {
	me := Recipient{Kind: "agent", ID: "ag_me"}
	for _, row := range []struct {
		name string
		msgs string // one letter per message, in send order
		acks []int  // 1-based positions acked, in order
		want []int  // the position each ack announces; 0 = none
	}{
		{"U T, ack T", "UT", []int{2}, []int{1}},
		{"T T, ack the last", "TT", []int{2}, []int{0}},
		{"U U T, ack T", "UUT", []int{3}, []int{2}},
		{"U T U, ack the last", "UTU", []int{3}, []int{3}},
		{"U T, ack U then T", "UT", []int{1, 2}, []int{1, 0}},
		{"T alone", "T", []int{1}, []int{0}},
		{"U alone", "U", []int{1}, []int{1}},
	} {
		t.Run(row.name, func(t *testing.T) {
			h := newHub(t)
			ctx, cancel := testCtx(t)
			defer cancel()
			got := make(chan uint64, 10)
			acks := make(chan uint64, 10)
			f, err := h.Subscribe(ctx, "wm_c", "ws_c", time.Now().Add(-time.Minute), me,
				func(seq uint64, _ []byte) { got <- seq }, func(seq uint64) { acks <- seq })
			if err != nil {
				t.Fatal(err)
			}
			defer f.Stop()
			var seqs []uint64
			for _, k := range row.msgs {
				m, err := NewMessage("org_1", "ws_c", Author{Kind: "agent", ID: "ag_1", Label: "a"}, "x", nil, "", time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if k == 'T' {
					if err := m.SetTo([]Recipient{me}); err != nil {
						t.Fatal(err)
					}
				}
				seq, _, err := h.Publish(ctx, m)
				if err != nil {
					t.Fatal(err)
				}
				seqs = append(seqs, seq)
				select {
				case <-got:
				case <-ctx.Done():
					t.Fatalf("sequence %d never delivered: %v", len(seqs), ctx.Err())
				}
			}
			for i, pos := range row.acks {
				if !f.Ack(seqs[pos-1]) {
					t.Fatalf("ack %d refused", pos)
				}
				want := uint64(0)
				if row.want[i] != 0 {
					want = seqs[row.want[i]-1]
				}
				// onAck runs right after the ack is stored. A row that
				// announces a message waits for it: a slow runner must not
				// turn a late announce into "announced nothing". A row that
				// announces nothing keeps its short window — waiting longer
				// there would mean waiting for something that must never
				// come, and that window is what makes "nothing" a check.
				if want == 0 {
					select {
					case a := <-acks:
						t.Fatalf("ack of #%d announced %d, want nothing", pos, a)
					case <-time.After(300 * time.Millisecond):
					}
					continue
				}
				select {
				case a := <-acks:
					if a != want {
						t.Fatalf("ack of #%d announced %d, want %d", pos, a, want)
					}
				case <-ctx.Done():
					t.Fatalf("ack of #%d announced nothing, want %d: %v", pos, want, ctx.Err())
				}
			}
		})
	}
}
