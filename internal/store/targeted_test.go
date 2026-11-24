package store_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/VBCDX/dispatch/internal/store"
)

func archived(id string, author store.Recipient, to []store.Recipient, root string, seq uint64) store.ArchivedMessage {
	return store.ArchivedMessage{
		ID: id, OrgID: "org_acme", WorkspaceID: "ws_rel", AuthorKind: author.Kind, AuthorID: author.ID,
		Body: "body of " + id, ThreadRootID: root, CreatedAt: time.Now(), Trk: "trk_" + id, StreamSeq: seq, To: to,
	}
}

// The archive keeps a targeted message's audience and one pending delivery
// per recipient; the list shows it only to its author and recipients; a
// thread root reports its audience; and a message list needs a viewer.
func TestArchiveAndListTargetedMessages(t *testing.T) {
	t.Parallel()
	seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
		dana := store.Recipient{Kind: "user", ID: "u_dana"}
		mia := store.Recipient{Kind: "user", ID: "u_mia"}
		alpha := store.Recipient{Kind: "agent", ID: "ag_alpha"}
		ravi := store.Recipient{Kind: "user", ID: "u_ravi"}
		for _, m := range []store.ArchivedMessage{
			archived("msg_t1", dana, []store.Recipient{mia, alpha}, "", 9001),
			archived("msg_t2", mia, []store.Recipient{dana, mia}, "msg_t1", 9002),
		} {
			if ok, err := st.ArchiveMessage(ctx, m); err != nil || !ok {
				t.Fatalf("archive %s: %v %v", m.ID, ok, err)
			}
		}
		// Archiving it again is a no-op: no second set of rows.
		if ok, err := st.ArchiveMessage(ctx, archived("msg_t1", dana, []store.Recipient{mia, alpha}, "", 9001)); err != nil || ok {
			t.Fatalf("re-archive: %v %v", ok, err)
		}

		ids := func(v store.Recipient, f store.MessageFilter) map[string][]store.Recipient {
			f.Viewer = v
			ms, err := st.ListMessages(ctx, "org_acme", "ws_rel", f)
			if err != nil {
				t.Fatal(err)
			}
			out := map[string][]store.Recipient{}
			for _, m := range ms {
				if m.Targeted {
					out[m.ID] = m.Audience.To
				}
			}
			return out
		}
		for name, row := range map[string]struct {
			v    store.Recipient
			want []string
		}{
			"the author":               {dana, []string{"msg_t1", "msg_t2"}},
			"a recipient":              {mia, []string{"msg_t1", "msg_t2"}},
			"an agent recipient":       {alpha, []string{"msg_t1"}},
			"a workspace admin":        {ravi, nil},
			"the agent's id as a user": {store.Recipient{Kind: "user", ID: "ag_alpha"}, nil},
		} {
			got := ids(row.v, store.MessageFilter{Limit: 100})
			if len(got) != len(row.want) {
				t.Errorf("%s sees %v, want %v", name, got, row.want)
			}
			for _, id := range row.want {
				if _, ok := got[id]; !ok {
					t.Errorf("%s misses %s: %v", name, id, got)
				}
			}
		}
		if got := ids(dana, store.MessageFilter{Limit: 100})["msg_t1"]; !reflect.DeepEqual(got, []store.Recipient{alpha, mia}) {
			t.Errorf("msg_t1's audience = %v", got)
		}
		// A thread's replies are filtered too.
		if got := ids(ravi, store.MessageFilter{ThreadRootID: "msg_t1"}); len(got) != 0 {
			t.Errorf("ravi sees replies %v", got)
		}
		if _, err := st.ListMessages(ctx, "org_acme", "ws_rel", store.MessageFilter{Limit: 1}); !errors.Is(err, store.ErrNoViewer) {
			t.Errorf("no viewer: %v", err)
		}
		if _, err := st.ListMessages(ctx, "org_acme", "ws_rel", store.MessageFilter{Viewer: store.Recipient{Kind: "user"}}); !errors.Is(err, store.ErrNoViewer) {
			t.Errorf("a viewer with no id: %v", err)
		}

		root, found, err := st.MessageThreadRoot(ctx, "org_acme", "ws_rel", "msg_t1")
		if err != nil || !found || root.Parent != "" || root.Author != dana || !reflect.DeepEqual(root.To, []store.Recipient{alpha, mia}) {
			t.Fatalf("root = %+v %v %v", root, found, err)
		}
		reply, found, err := st.MessageThreadRoot(ctx, "org_acme", "ws_rel", "msg_t2")
		if err != nil || !found || reply.Parent != "msg_t1" {
			t.Fatalf("reply = %+v %v %v", reply, found, err)
		}
		open, found, err := st.MessageThreadRoot(ctx, "org_acme", "ws_rel", "msg_01")
		if err != nil || !found || open.To != nil {
			t.Fatalf("an open root = %+v %v %v", open, found, err)
		}
		if _, found, err := st.MessageThreadRoot(ctx, "org_acme", "ws_rel", "msg_none"); err != nil || found {
			t.Fatalf("missing root: %v %v", found, err)
		}
		// A targeted root whose recipient rows are gone still reads as
		// targeted (its author only), never as open.
		if _, err := st.DB().ExecContext(ctx, `DELETE FROM message_recipients WHERE message_id = 'msg_t2'`); err != nil {
			t.Fatal(err)
		}
		if bare, found, err := st.MessageThreadRoot(ctx, "org_acme", "ws_rel", "msg_t2"); err != nil || !found || bare.To == nil || len(bare.To) != 0 {
			t.Fatalf("a targeted root with no rows = %+v %v %v", bare, found, err)
		}

		// Deliveries: one each for mia and alpha on msg_t1; dana only on
		// msg_t2 (mia wrote it, so it never wakes her).
		pending := func(v store.Recipient) []store.Delivery {
			d, err := st.ListDeliveries(ctx, "org_acme", "ws_rel", v, store.DeliveryFilter{State: "pending"})
			if err != nil {
				t.Fatal(err)
			}
			return d
		}
		if d := pending(mia); len(d) != 1 || d[0].MessageID != "msg_t1" || d[0].Seq != 9001 {
			t.Fatalf("mia's deliveries = %+v", d)
		}
		if d := pending(dana); len(d) != 1 || d[0].MessageID != "msg_t2" {
			t.Fatalf("dana's deliveries = %+v", d)
		}
		if d := pending(alpha); len(d) != 1 || d[0].State != "pending" || d[0].Attempts != 0 || d[0].AckedAt != nil {
			t.Fatalf("alpha's = %+v", d)
		}
		if d := pending(ravi); len(d) != 0 {
			t.Fatalf("ravi's = %+v", d)
		}
		if d, err := st.ListDeliveries(ctx, "org_acme", "ws_rel", mia, store.DeliveryFilter{State: "pending", After: 9001}); err != nil || len(d) != 0 {
			t.Fatalf("after 9001: %+v %v", d, err)
		}
		if d, err := st.ListDeliveries(ctx, "org_acme", "ws_rel", mia, store.DeliveryFilter{State: "pending", After: 9000}); err != nil || len(d) != 1 {
			t.Fatalf("after 9000: %+v %v", d, err)
		}

		id := pending(alpha)[0].ID
		now := time.UnixMilli(time.Now().UnixMilli()).UTC()
		if _, _, err := st.AckDelivery(ctx, "org_acme", "ws_rel", alpha, id, "carrier pigeon", now); err == nil {
			t.Fatal("a bad via was accepted")
		}
		for _, v := range []store.Recipient{mia, ravi, {Kind: "user", ID: "ag_alpha"}} {
			if _, _, err := st.AckDelivery(ctx, "org_acme", "ws_rel", v, id, "pull", now); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%v acked alpha's delivery: %v", v, err)
			}
		}
		if _, _, err := st.AckDelivery(ctx, "org_acme", "ws_other", alpha, id, "pull", now); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("acked from another workspace: %v", err)
		}
		// None of those refused acks touched alpha's delivery.
		if d := pending(alpha); len(d) != 1 || d[0].ID != id {
			t.Fatalf("after refused acks alpha's = %+v", d)
		}
		d, changed, err := st.AckDelivery(ctx, "org_acme", "ws_rel", alpha, id, "push", now)
		if err != nil || !changed || d.State != "acked" || d.AckedVia != "push" || !d.AckedAt.Equal(now) || d.MessageID != "msg_t1" || d.Seq != 9001 {
			t.Fatalf("ack = %+v %v %v", d, changed, err)
		}
		d, changed, err = st.AckDelivery(ctx, "org_acme", "ws_rel", alpha, id, "pull", now.Add(time.Minute))
		if err != nil || changed || d.AckedVia != "push" || !d.AckedAt.Equal(now) {
			t.Fatalf("second ack = %+v %v %v", d, changed, err)
		}
		if d := pending(alpha); len(d) != 0 {
			t.Fatalf("still pending: %+v", d)
		}
		if d, err := st.ListDeliveries(ctx, "org_acme", "ws_rel", alpha, store.DeliveryFilter{State: "acked"}); err != nil || len(d) != 1 || d[0].AckedVia != "push" || d[0].AckedAt == nil {
			t.Fatalf("acked: %+v %v", d, err)
		}
	})
}

// A failing table under a targeted message's writes and reads is an error,
// never a message stored or listed without its audience.
func TestTargetedStoreFailures(t *testing.T) {
	t.Parallel()
	mia := store.Recipient{Kind: "user", ID: "u_mia"}
	dana := store.Recipient{Kind: "user", ID: "u_dana"}
	for _, row := range []struct {
		name, sql string
		check     func(ctx context.Context, st *store.Store) error
	}{
		{"recipients table gone, archive", `DROP TABLE message_recipients`, func(ctx context.Context, st *store.Store) error {
			_, err := st.ArchiveMessage(ctx, archived("msg_f1", dana, []store.Recipient{mia}, "", 1))
			return err
		}},
		{"deliveries table gone, archive", `DROP TABLE deliveries`, func(ctx context.Context, st *store.Store) error {
			_, err := st.ArchiveMessage(ctx, archived("msg_f2", dana, []store.Recipient{mia}, "", 1))
			return err
		}},
		{"deliveries table gone, ack", `DROP TABLE deliveries`, func(ctx context.Context, st *store.Store) error {
			_, _, err := st.AckDelivery(ctx, "org_acme", "ws_rel", mia, "dlv_x", "pull", time.Now())
			return err
		}},
		{"tags table gone, list", `DROP TABLE message_tags`, func(ctx context.Context, st *store.Store) error {
			_, err := st.ListMessages(ctx, "org_acme", "ws_rel", store.MessageFilter{Viewer: dana})
			return err
		}},
		{"recipients table gone, list", `DROP TABLE message_recipients`, func(ctx context.Context, st *store.Store) error {
			_, err := st.ListMessages(ctx, "org_acme", "ws_rel", store.MessageFilter{Viewer: dana})
			return err
		}},
		{"messages table renamed, thread root", `ALTER TABLE messages RENAME TO messages_gone`, func(ctx context.Context, st *store.Store) error {
			_, _, err := st.MessageThreadRoot(ctx, "org_acme", "ws_rel", "msg_01")
			return err
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
				// A targeted message to list and to be a root, before the break.
				if _, err := st.ArchiveMessage(ctx, archived("msg_f0", dana, []store.Recipient{mia}, "", 1)); err != nil {
					t.Fatal(err)
				}
				if _, err := st.DB().ExecContext(ctx, row.sql); err != nil {
					t.Fatal(err)
				}
				if err := row.check(ctx, st); err == nil {
					t.Fatal("no error")
				}
			})
		})
	}
	// The thread root's own recipient read failing.
	seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
		if _, err := st.ArchiveMessage(ctx, archived("msg_f0", dana, []store.Recipient{mia}, "", 1)); err != nil {
			t.Fatal(err)
		}
		if _, err := st.DB().ExecContext(ctx, `DROP TABLE message_recipients`); err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.MessageThreadRoot(ctx, "org_acme", "ws_rel", "msg_f0"); err == nil {
			t.Fatal("no error")
		}
	})
}

// The push emitter's writes never undo an ack: an ack that lands between
// reading the due list and recording the offer wins, and expiry leaves acked
// deliveries alone.
func TestPushWritesNeverUndoAnAck(t *testing.T) {
	t.Parallel()
	seeded(t, func(t *testing.T, ctx context.Context, st *store.Store) {
		dana := store.Recipient{Kind: "user", ID: "u_dana"}
		mia := store.Recipient{Kind: "user", ID: "u_mia"}
		old := time.Now().Add(-30 * 24 * time.Hour)
		m := archived("msg_race", dana, []store.Recipient{mia}, "", 7)
		m.CreatedAt = old
		if _, err := st.ArchiveMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		due, err := st.DuePushes(ctx, time.Now(), 10)
		if err != nil || len(due) != 1 {
			t.Fatalf("due: %+v %v", due, err)
		}
		// The ack lands after the emitter read the list.
		if _, _, err := st.AckDelivery(ctx, "org_acme", "ws_rel", mia, due[0].ID, "pull", time.Now()); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if changed, err := st.RecordPush(ctx, due[0].ID, store.PushOutcome{Tried: true, NextAt: now}, now); err != nil || changed {
			t.Fatalf("RecordPush over an ack: changed %v, err %v", changed, err)
		}
		if changed, err := st.FailPush(ctx, due[0].ID, "unacked", now); err != nil || changed {
			t.Fatalf("FailPush over an ack: changed %v, err %v", changed, err)
		}
		if n, err := st.ExpirePending(ctx, now, now); err != nil || n != 0 {
			t.Fatalf("ExpirePending touched %d rows (err %v); the only one is acked", n, err)
		}
		ds, err := st.ListDeliveries(ctx, "org_acme", "ws_rel", mia, store.DeliveryFilter{State: "acked"})
		if err != nil || len(ds) != 1 || ds[0].Attempts != 0 {
			t.Fatalf("the acked delivery: %+v %v", ds, err)
		}
	})
}
