package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"xpush/server/internal/protocol"
)

func openStore(t *testing.T, path string) *Store {
	t.Helper()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func put(t *testing.T, s *Store, devices []string, m protocol.Message, at, expires int64, limit int) Receipt {
	t.Helper()
	for _, id := range devices {
		if err := s.CreateDevice(t.Context(), id, "", NewSecret(), at); err != nil && !errors.Is(err, ErrIDTaken) {
			t.Fatal(err)
		}
	}
	target := ""
	if len(devices) == 1 {
		target = devices[0]
	}
	r, err := s.Enqueue(t.Context(), target, 0, m, "", "", at, expires, limit)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDurableSequenceEpochAndAck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	s := openStore(t, path)
	epoch := s.Epoch
	if len(epoch) != 36 || epoch[14] != '4' {
		t.Fatal(epoch)
	}
	secret := "private-body-marker-only-until-ack"
	m := protocol.Message{Op: "post", To: "com.example", Body: secret}
	now := time.Now().UnixMilli()
	due := now + 60_000
	first := put(t, s, []string{"a", "b"}, m, now, due, 5)
	second := put(t, s, []string{"a"}, m, now+10, due, 5)
	if first.ID == second.ID || first.Seqs["a"] != 1 || first.Seqs["b"] != 1 || second.Seqs["a"] != 2 {
		t.Fatal(first, second)
	}
	if _, err := s.Ack(t.Context(), "a", 3, "", now+20); !errors.Is(err, ErrFutureAck) {
		t.Fatal(err)
	}
	acks, err := s.Ack(t.Context(), "a", 2, "notifications_disabled", now+60)
	if err != nil || len(acks) != 2 {
		t.Fatal(acks, err)
	}
	acks, err = s.Ack(t.Context(), "a", 2, "", now+70)
	if err != nil || len(acks) != 0 {
		t.Fatal(acks, err)
	}
	st, err := s.Stats(t.Context(), time.UnixMilli(now+100))
	if err != nil || st.Sent != 3 || st.Delivered != 1 || st.Failures["notifications_disabled"] != 1 || *st.Latency.Max != 60 {
		t.Fatal(st, err)
	}
	if d, _, err := s.Next(t.Context(), "b", 0, now); err != nil || d.Seq != 1 {
		t.Fatal(d, err)
	}
	if _, err := s.Ack(t.Context(), "b", 1, "", now+50); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte(secret)) {
		t.Fatal("acknowledged body remained in database", err)
	}
	s = openStore(t, path)
	if s.Epoch != epoch {
		t.Fatal("epoch changed after reopening")
	}
	if r := put(t, s, []string{"a", "b"}, m, now, due, 5); r.Seqs["a"] != 3 || r.Seqs["b"] != 2 {
		t.Fatal(r)
	}
	if fresh := openStore(t, filepath.Join(t.TempDir(), "new.db")); fresh.Epoch == epoch {
		t.Fatal("rebuilt database reused epoch")
	}
}

func TestCollapseLimitExpiryAndRetention(t *testing.T) {
	s := openStore(t, ":memory:")
	ctx := t.Context()
	now := time.Now()
	at := now.UnixMilli()
	m := protocol.Message{Op: "post", To: "com.a", CollapseID: "same"}
	dev := []string{"a"}
	put(t, s, []string{"a", "b"}, m, at, at+50, 2)
	m.To = "com.b"
	put(t, s, dev, m, at, at+300, 2)
	m.To = "com.a"
	r := put(t, s, dev, m, at, at+200, 2)
	if len(r.Dropped) != 1 || r.Dropped[0] != (Drop{"a", 1, "collapsed"}) {
		t.Fatal(r)
	}
	m.CollapseID = ""
	r = put(t, s, dev, m, at, at+100, 2)
	if len(r.Dropped) != 1 || r.Dropped[0] != (Drop{"a", 2, "queue_limit"}) {
		t.Fatal(r)
	}
	r = put(t, s, dev, m, at, at, 2)
	if len(r.Dropped) != 1 || r.Dropped[0] != (Drop{"a", 5, "expired"}) {
		t.Fatal(r)
	}
	d, _, err := s.Next(ctx, "a", 0, at+150)
	if err != nil || d.Seq != 3 {
		t.Fatal(d, err)
	}
	if _, skipped, err := s.Next(ctx, "a", 3, at+150); !errors.Is(err, sql.ErrNoRows) || len(skipped) != 1 {
		t.Fatal(err)
	}
	drops, err := s.Cleanup(ctx, time.UnixMilli(at+150), "")
	if err != nil || len(drops) != 1 {
		t.Fatal(drops, err)
	}
	old := now.Add(-8 * 24 * time.Hour).UnixMilli()
	put(t, s, []string{"long"}, m, old, at+86400000, 1)
	if err := s.Heartbeat(ctx, "a", old, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Cleanup(ctx, now, ""); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"SELECT count(*) FROM history WHERE ts<? AND device<>'long'", "SELECT count(*) FROM heartbeats WHERE ts<?"} {
		var n int
		if err := s.db.QueryRow(q, at).Scan(&n); err != nil || n != 0 {
			t.Fatal(n, err)
		}
	}
	acks, err := s.Ack(ctx, "long", 1, "", at)
	if err != nil || len(acks) != 1 || acks[0].LatencyMS != at-old {
		t.Fatal(acks, err)
	}
}

func TestBroadcastRollback(t *testing.T) {
	s := openStore(t, ":memory:")
	_, err := s.db.Exec(`CREATE TRIGGER reject BEFORE INSERT ON queue WHEN NEW.device='b'
		BEGIN SELECT RAISE(ABORT,'simulated disk error'); END`)
	if err != nil {
		t.Fatal(err)
	}
	m := protocol.Message{Op: "post"}
	for _, id := range []string{"a", "b"} {
		if err := s.CreateDevice(t.Context(), id, "", NewSecret(), 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Enqueue(context.Background(), "", 0, m, "", "", 0, 1, 9); err == nil {
		t.Fatal("expected rollback")
	}
	if r := put(t, s, []string{"a"}, m, 0, 1, 9); r.Seqs["a"] != 1 {
		t.Fatal(r)
	}
}

func TestPercentilesAndWindow(t *testing.T) {
	s := openStore(t, ":memory:")
	now := time.Now()
	ctx := t.Context()
	for i := int64(1); i <= 21; i++ {
		at := now.UnixMilli() - 100
		if i == 21 {
			at -= 25 * 3600000
		}
		r := put(t, s, []string{"a"}, protocol.Message{}, at, at+1000, 10)
		if _, err := s.Ack(ctx, "a", r.Seqs["a"], "", at+i); err != nil {
			t.Fatal(err)
		}
	}
	st, err := s.Stats(ctx, now)
	if err != nil || st.Sent != 20 || st.Delivered != 20 || *st.Latency.P50 != 10 || *st.Latency.P95 != 19 || *st.Latency.Max != 20 {
		t.Fatal(st, err)
	}
}

func TestAckAcrossExpiryGap(t *testing.T) {
	s := openStore(t, ":memory:")
	dev := []string{"one"}
	m := protocol.Message{Op: "post"}
	put(t, s, dev, m, 1000, 1100, 4)
	put(t, s, dev, m, 1000, 1020, 4)
	put(t, s, dev, m, 1000, 2000, 4)
	first, _, err := s.Next(t.Context(), "one", 0, 1000)
	if err != nil || first.Seq != 1 {
		t.Fatal(first, err)
	}
	next, gaps, err := s.Next(t.Context(), "one", first.Seq, 1050)
	if err != nil || next.Seq != 3 || len(gaps) != 1 || gaps[0].Seq != 2 {
		t.Fatal(next, gaps, err)
	}
	confirmed, err := s.Ack(t.Context(), "one", 3, "gave_up", 1200)
	if err != nil || len(confirmed) != 2 {
		t.Fatal(confirmed, err)
	}
	stats, err := s.Stats(t.Context(), time.UnixMilli(1200))
	if err != nil || stats.Delivered != 1 || stats.Failures["gave_up"] != 1 {
		t.Fatal(stats, err)
	}
}
