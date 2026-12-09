package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"xpush/server/internal/protocol"
)

const schema = `
CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS devices(id TEXT PRIMARY KEY, seq INTEGER NOT NULL, last_heartbeat INTEGER);
CREATE TABLE IF NOT EXISTS queue(
 device TEXT NOT NULL, seq INTEGER NOT NULL, ts INTEGER NOT NULL, expires INTEGER NOT NULL,
 pkg TEXT NOT NULL, collapse_id TEXT NOT NULL, message BLOB NOT NULL, PRIMARY KEY(device,seq));
CREATE INDEX IF NOT EXISTS queue_collapse ON queue(device,pkg,collapse_id);
CREATE INDEX IF NOT EXISTS queue_expiry ON queue(expires);
CREATE TABLE IF NOT EXISTS history(device TEXT NOT NULL, seq INTEGER NOT NULL, ts INTEGER NOT NULL,
 acked INTEGER, result TEXT, PRIMARY KEY(device,seq));
CREATE INDEX IF NOT EXISTS history_sent ON history(ts);
CREATE INDEX IF NOT EXISTS history_acked ON history(acked);
CREATE TABLE IF NOT EXISTS heartbeats(device TEXT NOT NULL, ts INTEGER NOT NULL, interval_ms INTEGER);
CREATE INDEX IF NOT EXISTS heartbeats_device_time ON heartbeats(device,ts);
CREATE TABLE IF NOT EXISTS icons(sha TEXT PRIMARY KEY, png BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS icon_names(name TEXT PRIMARY KEY, sha TEXT NOT NULL);
`

type Store struct {
	db     *sql.DB
	Epoch  string
	fcmKey []byte // AES-256 key for FCM credential encryption; nil disables FCM
}

// SetFCMKey installs the master key used to encrypt device MCS credentials.
// A nil or wrong-length key leaves the FCM feature disabled.
func (s *Store) SetFCMKey(key []byte) {
	if len(key) == 32 {
		s.fcmKey = key
	}
}

// FCMEnabled reports whether a usable FCM master key is configured.
func (s *Store) FCMEnabled() bool { return len(s.fcmKey) == 32 }

func uuid() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func Open(path string) (*Store, error) {
	// Configure every physical connection, including replacements after I/O errors.
	file := url.URL{Path: filepath.ToSlash(path)}
	db, err := sql.Open("sqlite", "file:"+file.EscapedPath()+"?_pragma=busy_timeout(5000)&_pragma=secure_delete(ON)")
	if err != nil {
		return nil, err
	}
	// A single connection serializes writers.
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(0)
	s := &Store{db: db}
	if err = s.migrate(); err == nil {
		_, err = db.Exec("INSERT OR IGNORE INTO meta VALUES('epoch',?)", uuid())
	}
	if err == nil {
		err = db.QueryRow("SELECT value FROM meta WHERE key='epoch'").Scan(&s.Epoch)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error                   { return s.db.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *Store) transaction(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) PutIcon(ctx context.Context, name string, png []byte) (string, error) {
	hash := sha256.Sum256(png)
	sha := hex.EncodeToString(hash[:])
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO icons VALUES(?,?)", sha, png); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO icon_names VALUES(?,?)", name, sha)
		return err
	})
	return sha, err
}

func (s *Store) Icon(ctx context.Context, sha string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, "SELECT png FROM icons WHERE sha=?", sha).Scan(&data)
	return data, err
}

var ErrUnknownDevice = errors.New("unknown device")
var ErrNoDevices = errors.New("no devices")
var ErrIcon = errors.New("unknown icon")
var ErrFutureAck = errors.New("ack exceeds device sequence")

type Drop struct {
	Device string
	Seq    int64
	Reason string
}
type Receipt struct {
	ID      string           `json:"id"`
	Seqs    map[string]int64 `json:"seqs"`
	Dropped []Drop           `json:"-"`
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func drop(ctx context.Context, db querier, reason, query string, args ...any) ([]Drop, error) {
	rows, err := db.QueryContext(ctx, query+" RETURNING device,seq", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var drops []Drop
	for rows.Next() {
		d := Drop{Reason: reason}
		if err := rows.Scan(&d.Device, &d.Seq); err != nil {
			return nil, err
		}
		drops = append(drops, d)
	}
	return drops, rows.Err()
}

func (s *Store) Enqueue(ctx context.Context, deviceID string, tokenID int64, m protocol.Message, icon, smallIcon string, ts, expires int64, limit int) (Receipt, error) {
	res := Receipt{ID: uuid(), Seqs: make(map[string]int64)}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT id FROM device_credentials WHERE revoked_at IS NULL AND (?='' OR id=?) ORDER BY id", deviceID, deviceID)
		if err != nil {
			return err
		}
		var targets []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			targets = append(targets, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(targets) == 0 {
			if deviceID != "" {
				return ErrUnknownDevice
			}
			return ErrNoDevices
		}
		for _, ref := range []struct {
			name string
			sha  *string
		}{{icon, &m.IconSHA}, {smallIcon, &m.SmallIconSHA}} {
			if ref.name == "" {
				continue
			}
			err := tx.QueryRowContext(ctx, "SELECT sha FROM icon_names WHERE name=?", ref.name).Scan(ref.sha)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrIcon
			}
			if err != nil {
				return err
			}
		}
		data, err := json.Marshal(m)
		if err != nil {
			return err
		}
		for _, device := range targets {
			if err := res.enqueueDevice(ctx, tx, device, tokenID, m, data, ts, expires, limit, true); err != nil {
				return err
			}
		}
		return nil
	})
	return res, err
}

func (res *Receipt) enqueueDevice(ctx context.Context, tx *sql.Tx, device string, tokenID int64, m protocol.Message, data []byte, ts, expires int64, limit int, collapse bool) error {
	var seq int64
	err := tx.QueryRowContext(ctx, `INSERT INTO devices(id,seq) VALUES(?,1)
		ON CONFLICT(id) DO UPDATE SET seq=seq+1 RETURNING seq`, device).Scan(&seq)
	if err != nil {
		return err
	}
	res.Seqs[device] = seq
	expired, err := drop(ctx, tx, "expired", "DELETE FROM queue WHERE device=? AND expires<=?", device, ts)
	if err != nil {
		return err
	}
	res.Dropped = append(res.Dropped, expired...)
	_, err = tx.ExecContext(ctx, `INSERT INTO history(device,seq,ts,pkg,token_id,message_id,op,collapse_id,user_id)
		VALUES(?,?,?,?,?,?,?,?,?)`, device, seq, ts, m.To, tokenID, res.ID, m.Op, m.CollapseID, m.UserID)
	if err != nil {
		return err
	}
	if expires <= ts {
		res.Dropped = append(res.Dropped, Drop{Device: device, Seq: seq, Reason: "expired"})
		return nil
	}
	if collapse && m.CollapseID != "" {
		old, err := drop(ctx, tx, "collapsed", "DELETE FROM queue WHERE device=? AND pkg=? AND collapse_id=?", device, m.To, m.CollapseID)
		if err != nil {
			return err
		}
		res.Dropped = append(res.Dropped, old...)
		// Distinguish posts displaced by this key from unrelated expiry or eviction.
		for _, d := range old {
			if _, err := tx.ExecContext(ctx, "UPDATE history SET collapsed=1 WHERE device=? AND seq=?", d.Device, d.Seq); err != nil {
				return err
			}
		}
	}
	op := m.Op
	if op == "" {
		op = "post"
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO queue(device,seq,ts,expires,pkg,collapse_id,message,token_id,op) VALUES(?,?,?,?,?,?,?,?,?)", device, seq, ts, expires, m.To, m.CollapseID, data, tokenID, op)
	if err != nil {
		return err
	}
	// Push/cancel keep their own quota; FCM rows are trimmed separately.
	old, err := drop(ctx, tx, "queue_limit", `DELETE FROM queue WHERE device=? AND op<>'fcm' AND seq IN
		(SELECT seq FROM queue WHERE device=? AND op<>'fcm' ORDER BY seq DESC LIMIT -1 OFFSET ?)`, device, device, limit)
	if err != nil {
		return err
	}
	res.Dropped = append(res.Dropped, old...)

	return nil
}

func (s *Store) Next(ctx context.Context, device string, after, now int64) (protocol.Delivery, []Drop, error) {
	var dropped []Drop
	for {
		d := protocol.Delivery{Type: "msg"}
		var expires int64
		err := s.db.QueryRowContext(ctx, "SELECT seq,ts,message,expires,op FROM queue WHERE device=? AND seq>? ORDER BY seq LIMIT 1", device, after).Scan(&d.Seq, &d.TS, &d.Message, &expires, &d.Op)
		if err != nil || expires > now {
			return d, dropped, err
		}
		// Retire skipped sequences before offering a higher one. A later
		// cumulative ack must not count never-delivered expired messages.
		expired, err := drop(ctx, s.db, "expired", "DELETE FROM queue WHERE device=? AND seq>? AND expires<=?", device, after, now)
		if err != nil {
			return protocol.Delivery{}, dropped, err
		}
		dropped = append(dropped, expired...)
	}
}

type Confirmation struct {
	Seq, LatencyMS int64
	Result         string
}

func (s *Store) Ack(ctx context.Context, device string, seq int64, result string, now int64) ([]Confirmation, error) {
	return s.ack(ctx, device, seq, result, now, false)
}

func (s *Store) Resume(ctx context.Context, device, epoch string, seq, now int64) ([]Confirmation, error) {
	if epoch != "" && epoch != s.Epoch {
		return nil, nil
	}
	// Hello covers existing rows only. Never advance the durable sequence
	// counter from a client's watermark, even if it is ahead of the queue.
	return s.ack(ctx, device, seq, "", now, true)
}

func (s *Store) ack(ctx context.Context, device string, seq int64, result string, now int64, resume bool) ([]Confirmation, error) {
	var confirmed []Confirmation
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var high int64
		if err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT seq FROM devices WHERE id=?),0)", device).Scan(&high); err != nil {
			return err
		}
		if (!resume && seq > high) || seq < 0 {
			return ErrFutureAck
		}
		// A pre-v3 queue row may have already lost its history before migration.
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO history(device,seq,ts,pkg,token_id)
			SELECT device,seq,ts,pkg,token_id FROM queue WHERE device=? AND seq<=?`, device, seq); err != nil {
			return err
		}
		// Only the explicit endpoint of an ack can confirm an already dropped row.
		// A relayed FCM row below the acknowledged seq that was never dispatched was
		// skipped for a module without the fcm capability: it was not delivered.
		rows, err := tx.QueryContext(ctx, `UPDATE history SET acked=?, result=CASE WHEN seq=? THEN ?
			WHEN op='fcm' AND dispatched=0 THEN 'fcm_unsupported' ELSE '' END
			WHERE device=? AND acked IS NULL AND recall_result<>'removed' AND seq IN
			(SELECT seq FROM queue WHERE device=? AND seq<=? UNION ALL SELECT ?)
			RETURNING seq, max(0,acked-ts),result,coalesce(op,''),coalesce(pkg,'')`, now, seq, result, device, device, seq, seq)
		if err != nil {
			return err
		}
		type relayed struct{ pkg, result string }
		var fcmAcks []relayed
		for rows.Next() {
			var c Confirmation
			var op, pkg string
			if err := rows.Scan(&c.Seq, &c.LatencyMS, &c.Result, &op, &pkg); err != nil {
				rows.Close()
				return err
			}
			confirmed = append(confirmed, c)
			if op == "fcm" {
				fcmAcks = append(fcmAcks, relayed{pkg, c.Result})
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		// Relayed FCM outcomes feed the per-app counters next to recv/filtered.
		for _, a := range fcmAcks {
			field := "delivered"
			if a.result != "" {
				field = "failed"
			}
			if err := fcmBump(ctx, tx, device, a.pkg, now, field); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM queue WHERE device=? AND seq<=?", device, seq)
		return err
	})
	return confirmed, err
}

func (s *Store) Cleanup(ctx context.Context, now time.Time, pwTag string) ([]Drop, error) {
	cutoff := now.Add(-7 * 24 * time.Hour).UnixMilli()
	var expired []Drop
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var err error
		expired, err = drop(ctx, tx, "expired", "DELETE FROM queue WHERE expires<=?", now.UnixMilli())
		if err != nil {
			return err
		}
		// Keep a broadcast's full device result while any sibling is retained or pending.
		if _, err = tx.ExecContext(ctx, `DELETE FROM history WHERE max(coalesce(acked,ts),coalesce(recalled_at,ts)) < ?
			AND NOT EXISTS (SELECT 1 FROM queue q WHERE q.device=history.device AND q.seq=history.seq)
			AND NOT EXISTS (SELECT 1 FROM history peer LEFT JOIN queue q USING(device,seq)
				WHERE peer.message_id=history.message_id AND
				(q.seq IS NOT NULL OR max(coalesce(peer.acked,peer.ts),coalesce(peer.recalled_at,peer.ts))>=?))`, cutoff, cutoff); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM admin_sessions WHERE expires_at<=? OR pw_tag<>?", now.UnixMilli(), pwTag); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM heartbeats WHERE ts < ?", cutoff)
		return err
	})
	return expired, err
}
