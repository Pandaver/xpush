package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"xpush/server/internal/protocol"
)

func mark(t *testing.T, s *Store, device string, seq, at int64) {
	t.Helper()
	if ok, err := s.MarkDispatched(t.Context(), device, seq, at); err != nil || !ok {
		t.Fatalf("mark %s/%d: %v %v", device, seq, ok, err)
	}
}

func recall(t *testing.T, s *Store, id string, now time.Time, want map[string]string) RecallReceipt {
	t.Helper()
	r, err := s.Recall(t.Context(), id, TokenAuth{}, now, 100)
	if err != nil || r.ID != id || !maps.Equal(r.Devices, want) {
		t.Fatalf("recall: %+v, %v; want %v", r, err, want)
	}
	return r
}

func TestRecallBroadcast(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recall.db")
	s := openStore(t, path)
	ctx, now := t.Context(), time.Now()
	ts := now.UnixMilli()
	m := protocol.Message{Op: "post", To: "com.app", Title: "original", UserID: 999}
	put(t, s, []string{"inflight"}, m, ts, ts+10000, 100)
	sent := put(t, s, []string{"offline", "inflight", "displayed", "failed"}, m, ts, ts+10000, 100)
	for _, device := range []string{"inflight", "displayed", "failed"} {
		mark(t, s, device, sent.Seqs[device], ts)
	}
	for dev, reason := range map[string]string{"displayed": "", "failed": "notifications_disabled"} {
		if _, err := s.Ack(ctx, dev, sent.Seqs[dev], reason, ts); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{"offline": "removed", "inflight": "recalled", "displayed": "recalled", "failed": "not_delivered"}
	r := recall(t, s, sent.ID, now, want)
	if len(r.Commands.Seqs) != 2 {
		t.Fatal(r)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, path)
	if r := recall(t, s, sent.ID, now, want); len(r.Commands.Seqs) != 0 {
		t.Fatal("duplicate commands", r)
	}
	for _, dev := range []string{"inflight", "displayed"} {
		d, _, err := s.Next(ctx, dev, sent.Seqs[dev], ts)
		var cmd protocol.Message
		if err != nil || json.Unmarshal(d.Message, &cmd) != nil || d.Seq != sent.Seqs[dev]+1 ||
			!reflect.DeepEqual(cmd, protocol.Message{Op: "cancel", To: m.To, Ref: sent.Seqs[dev], UserID: 999}) {
			t.Fatal(dev, d, cmd, err)
		}
	}
	// A late ACK of the in-flight post still counts. A removed post cannot be confirmed.
	for _, dev := range []string{"inflight", "offline"} {
		if _, err := s.Ack(ctx, dev, sent.Seqs[dev], "", ts); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := s.Stats(ctx, now)
	if err != nil || stats.Sent != 6 || stats.Removed != 1 || stats.Delivered != 3 || stats.Failures["notifications_disabled"] != 1 {
		t.Fatal(stats, err)
	}
	hours, recent, _, err := s.History(ctx, now)
	if err != nil || hours[23].Sent != 6 || hours[23].Removed != 1 || hours[23].Delivered != 3 {
		t.Fatal(hours, err)
	}
	for _, row := range recent {
		if row.ID == nil || row.Op == nil {
			t.Fatal(row)
		}
		if *row.ID == sent.ID && (*row.Op != "post" || row.RecallResult != want[row.Device] || (row.Device != "failed" && row.State != "recalled")) {
			t.Fatal(row)
		}
		if *row.Op == "cancel" && row.RecallResult != "" {
			t.Fatal(row)
		}
	}
}

func TestRecallCollapse(t *testing.T) {
	now := time.Now()
	ts := now.UnixMilli()
	ctx := t.Context()
	m := protocol.Message{Op: "post", To: "com.app", UserID: 999, CollapseID: "tag"}
	for _, tc := range []struct {
		name         string
		markOriginal bool
		successor    string
		want         string
	}{
		{"pending successor", false, "pending", "replaced"},
		{"displaced without a live successor", false, "expired", "not_delivered"},
		{"dispatched successor", true, "dispatched", "replaced"},
		{"displayed successor", true, "success", "replaced"},
		{"failed successor", true, "failure", "recalled"},
		{"expired successor", true, "expired", "recalled"},
		{"same server collapse key", true, "other user", "replaced"},
		{"unreplaced", true, "", "recalled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openStore(t, ":memory:")
			dev := []string{"a"}
			original := put(t, s, dev, m, ts, ts+60000, 20)
			if tc.markOriginal {
				mark(t, s, "a", 1, ts)
			}
			if tc.successor != "" {
				n := m
				if tc.successor == "other user" {
					n.UserID = 0
				}
				put(t, s, dev, n, ts, ts+60000, 20)
				switch tc.successor {
				case "success", "failure", "dispatched":
					mark(t, s, "a", 2, ts)
					if tc.successor != "dispatched" {
						reason := ""
						if tc.successor == "failure" {
							reason = "no_package"
						}
						if _, err := s.Ack(ctx, "a", 2, reason, ts); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			at := now
			if tc.successor == "expired" {
				at = at.Add(time.Minute)
			}
			r := recall(t, s, original.ID, at, map[string]string{"a": tc.want})
			if ok, err := s.MarkDispatched(ctx, "a", 1, at.UnixMilli()); err != nil || ok {
				t.Fatal("original survived", err)
			}
			if tc.want != "recalled" {
				if len(r.Commands.Seqs) != 0 {
					t.Fatal(r)
				}
				if tc.successor == "pending" {
					mark(t, s, "a", 2, ts)
				}
				return
			}
			d, _, err := s.Next(ctx, "a", r.Commands.Seqs["a"]-1, at.UnixMilli())
			var cmd protocol.Message
			if err != nil || json.Unmarshal(d.Message, &cmd) != nil || !reflect.DeepEqual(cmd, protocol.Message{Op: "cancel", To: m.To, UserID: 999, CollapseID: "tag"}) {
				t.Fatal(d, cmd, err)
			}
		})
	}
}

func TestRecallExpiryEvictionAndRetention(t *testing.T) {
	s := openStore(t, ":memory:")
	ctx, now := t.Context(), time.Now()
	ts := now.UnixMilli()
	m := protocol.Message{Op: "post", To: "com.app"}
	dev := []string{"a"}
	expired := put(t, s, dev, m, ts-1000, ts, 1)
	recall(t, s, expired.ID, now, map[string]string{"a": "not_delivered"})
	evicted := put(t, s, dev, m, ts, ts+60000, 1)
	put(t, s, dev, m, ts, ts+60000, 1)
	recall(t, s, evicted.ID, now, map[string]string{"a": "not_delivered"})
	old := now.Add(-8 * 24 * time.Hour).UnixMilli()
	stale := put(t, s, dev, m, old, old, 1)
	if _, err := s.Recall(ctx, stale.ID, TokenAuth{}, now, 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	long := put(t, s, []string{"a", "b"}, m, old, ts+60000, 1)
	if _, err := s.Ack(ctx, "a", long.Seqs["a"], "", old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Cleanup(ctx, now, ""); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a": "recalled", "b": "removed"}
	recall(t, s, long.ID, now, want)
	recall(t, s, long.ID, now, want)
	if _, err := s.Recall(ctx, long.ID, TokenAuth{}, now.Add(8*24*time.Hour), 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
}

func TestRecallUnsentDropBeforeLaterPost(t *testing.T) {
	s := openStore(t, ":memory:")
	now := time.Now()
	ts := now.UnixMilli()
	m := protocol.Message{Op: "post", To: "com.app", CollapseID: "tag"}
	dev := []string{"a"}
	expired := put(t, s, dev, m, ts-5, ts-4, 1)
	evicted := put(t, s, dev, m, ts-3, ts+100, 1)
	put(t, s, dev, protocol.Message{Op: "post", To: "com.other"}, ts-2, ts+100, 1)
	put(t, s, dev, m, ts-1, ts+100, 1)
	for _, id := range []string{expired.ID, evicted.ID} {
		recall(t, s, id, now, map[string]string{"a": "not_delivered"})
	}
}

func TestRecallRetainsReplacementEvidence(t *testing.T) {
	s := openStore(t, ":memory:")
	now := time.Now()
	old := now.Add(-8 * 24 * time.Hour).UnixMilli()
	m := protocol.Message{Op: "post", To: "com.app", CollapseID: "tag"}
	first := put(t, s, []string{"a", "b"}, m, old, now.Add(time.Hour).UnixMilli(), 10)
	mark(t, s, "a", 1, old)
	second := put(t, s, []string{"a"}, m, old+1, old+100, 10)
	mark(t, s, "a", 2, old+2)
	if _, err := s.Ack(t.Context(), "a", 2, "", old+3); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Cleanup(t.Context(), now, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recall(t.Context(), second.ID, TokenAuth{}, now, 10); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	recall(t, s, first.ID, now, map[string]string{"a": "replaced", "b": "removed"})
}

func TestRecallRollsBackOnCommandFailure(t *testing.T) {
	s := openStore(t, ":memory:")
	now := time.Now()
	m := protocol.Message{Op: "post", To: "com.app"}
	sent := put(t, s, []string{"a", "b"}, m, now.UnixMilli(), now.Add(time.Hour).UnixMilli(), 10)
	mark(t, s, "b", 1, now.UnixMilli())
	if _, err := s.db.Exec(`CREATE TRIGGER reject BEFORE INSERT ON queue BEGIN SELECT RAISE(ABORT,'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recall(t.Context(), sent.ID, TokenAuth{}, now, 10); err == nil {
		t.Fatal("expected transaction failure")
	}
	for _, dev := range []string{"a", "b"} {
		if d, _, err := s.Next(t.Context(), dev, 0, now.UnixMilli()); err != nil || d.Seq != 1 {
			t.Fatal(dev, d, err)
		}
	}
	if _, err := s.db.Exec("DROP TRIGGER reject"); err != nil {
		t.Fatal(err)
	}
	r := recall(t, s, sent.ID, now, map[string]string{"a": "removed", "b": "recalled"})
	if r.Commands.Seqs["b"] != 2 {
		t.Fatal(r)
	}
}

func TestConcurrentRecallAndDispatch(t *testing.T) {
	s := openStore(t, ":memory:")
	ctx, now := t.Context(), time.Now()
	for range 10 {
		sent := put(t, s, []string{"a"}, protocol.Message{Op: "post", To: "com.app"}, now.UnixMilli(), now.Add(time.Minute).UnixMilli(), 100)
		start := make(chan struct{})
		type attempt struct {
			receipt RecallReceipt
			err     error
		}
		attempts := make(chan attempt, 2)
		for range 2 {
			go func() {
				<-start
				r, err := s.Recall(ctx, sent.ID, TokenAuth{}, now, 100)
				attempts <- attempt{r, err}
			}()
		}
		close(start)
		marked, err := s.MarkDispatched(ctx, "a", sent.Seqs["a"], now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		want, commands := "removed", 0
		if marked {
			want, commands = "recalled", 1
		}
		total := 0
		for range 2 {
			r := <-attempts
			if r.err != nil || r.receipt.Devices["a"] != want {
				t.Fatal(r, want)
			}
			total += len(r.receipt.Commands.Seqs)
		}
		if total != commands {
			t.Fatalf("enqueued %d cancels, want %d", total, commands)
		}
	}
}

func TestRecallMigrationFromV2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v2.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(schema + credentialsSchema + `
		ALTER TABLE history ADD COLUMN pkg TEXT;
		ALTER TABLE history ADD COLUMN token_id INTEGER;
		ALTER TABLE queue ADD COLUMN token_id INTEGER;
		INSERT INTO devices(id,seq) VALUES('a',1);
		INSERT INTO queue VALUES('a',1,100,1000,'com.app','',CAST('{"op":"post","to":"com.app","title":"old"}' AS BLOB),0);
		PRAGMA user_version=2;`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	ctx := t.Context()
	d, _, err := s.Next(ctx, "a", 0, 200)
	if err != nil || d.Seq != 1 {
		t.Fatal(d, err)
	}
	mark(t, s, "a", 1, 200)
	if acks, err := s.Ack(ctx, "a", 1, "", 200); err != nil || len(acks) != 1 {
		t.Fatal(acks, err)
	}
	hour := time.UnixMilli(201)
	_, rows, _, err := s.History(ctx, hour)
	if err != nil || len(rows) != 1 || rows[0].ID != nil || rows[0].State != "delivered" {
		t.Fatal(rows, err)
	}
	if _, err := s.Recall(ctx, uuid(), TokenAuth{}, hour, 2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	sent := put(t, s, []string{"a"}, protocol.Message{Op: "post", To: "com.app"}, 201, 1000, 2)
	if sent.Seqs["a"] != 2 {
		t.Fatal(sent)
	}
	mark(t, s, "a", 2, 202)
	if _, err := s.Ack(ctx, "a", 2, "", 203); err != nil {
		t.Fatal(err)
	}
	recall(t, s, sent.ID, time.UnixMilli(204), map[string]string{"a": "recalled"})
}

func TestRecallMigrationFromAdminSecurity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v3.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := old.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for _, step := range []func(*sql.Tx) error{migrateCredentials, migrateAdminSecurity} {
		if err := step(tx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO admin_recovery_codes VALUES('h',1); PRAGMA user_version=3;`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	old.Close()
	s := openStore(t, path)
	var version, codes, cols int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 7 {
		t.Fatal(version, err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM admin_recovery_codes").Scan(&codes); err != nil || codes != 1 {
		t.Fatal(codes, err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM pragma_table_info('history') WHERE name IN ('message_id','recall_result')").Scan(&cols); err != nil || cols != 2 {
		t.Fatal(cols, err)
	}
}
