package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"xpush/server/internal/protocol"
)

// Internal collapse-id prefix for FCM queue rows. It uses a control byte that
// never appears in a user-supplied collapse id, so FCM collapse never collides
// with push/cancel collapse in either direction while sharing the queue table.
const fcmCollapsePrefix = "\x1ffcm:"

var (
	ErrFCMUnavailable = errors.New("fcm: no master key configured")
	ErrFCMNotEnabled  = errors.New("fcm: device not enabled")
)

// --- credential encryption (AES-256-GCM, AAD-bound to device + android id) ---

func fcmKeyFingerprint(key []byte) string {
	h := sha256.Sum256(key)
	return hex.EncodeToString(h[:8])
}

func (s *Store) sealToken(device, androidID string, token uint64) (ct, nonce []byte, fp string, err error) {
	if len(s.fcmKey) != 32 {
		return nil, nil, "", ErrFCMUnavailable
	}
	block, err := aes.NewCipher(s.fcmKey)
	if err != nil {
		return nil, nil, "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, "", err
	}
	nonce = make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, "", err
	}
	aad := []byte(device + "\x00" + androidID)
	ct = gcm.Seal(nil, nonce, []byte(strconv.FormatUint(token, 10)), aad)
	return ct, nonce, fcmKeyFingerprint(s.fcmKey), nil
}

func (s *Store) openToken(device, androidID string, ct, nonce []byte) (uint64, error) {
	if len(s.fcmKey) != 32 {
		return 0, ErrFCMUnavailable
	}
	block, err := aes.NewCipher(s.fcmKey)
	if err != nil {
		return 0, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return 0, err
	}
	aad := []byte(device + "\x00" + androidID)
	pt, err := gcm.Open(nil, nonce, ct, aad)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(string(pt), 10, 64)
}

// --- device credentials & state ---

type FCMDevice struct {
	Device      string
	AndroidID   string
	Enabled     bool
	HasCreds    bool
	Generation  int64
	LastCheckin int64
	UpdatedAt   int64
}

// SetFCMCreds stores (encrypted) MCS credentials for a device, enables the
// feature, and bumps the generation so a replaced connection cannot re-enable
// an old credential.
func (s *Store) SetFCMCreds(ctx context.Context, device, androidID string, token uint64, now int64) (int64, error) {
	ct, nonce, fp, err := s.sealToken(device, androidID, token)
	if err != nil {
		return 0, err
	}
	var gen int64
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
INSERT INTO fcm_devices(device,enabled,android_id,token_cipher,token_nonce,key_fp,generation,created_at,updated_at)
 VALUES(?,1,?,?,?,?,1,?,?)
 ON CONFLICT(device) DO UPDATE SET enabled=1, android_id=excluded.android_id,
  token_cipher=excluded.token_cipher, token_nonce=excluded.token_nonce, key_fp=excluded.key_fp,
  generation=fcm_devices.generation+1, updated_at=excluded.updated_at
 RETURNING generation`, device, androidID, ct, nonce, fp, now, now).Scan(&gen)
	})
	return gen, err
}

// UpdateFCMCreds replaces the credential of a device that still holds one and
// switches the takeover on. With running set it only accepts a takeover that is
// on (a refresh); otherwise a paused one too (a resume). Either way it returns
// ErrFCMNotEnabled when the credential was cleared, so a stale page on the phone
// cannot revive a takeover without the consent a fresh SetFCMCreds asks for.
func (s *Store) UpdateFCMCreds(ctx context.Context, device, androidID string, token uint64, now int64, running bool) (int64, error) {
	ct, nonce, fp, err := s.sealToken(device, androidID, token)
	if err != nil {
		return 0, err
	}
	var gen int64
	err = s.db.QueryRowContext(ctx, `UPDATE fcm_devices SET enabled=1, android_id=?, token_cipher=?, token_nonce=?, key_fp=?,
		generation=generation+1, updated_at=? WHERE device=? AND token_cipher IS NOT NULL AND (enabled=1 OR NOT ?) RETURNING generation`,
		androidID, ct, nonce, fp, now, device, running).Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrFCMNotEnabled
	}
	return gen, err
}

// MarkFCMSkipped records that a relayed row was passed over for a session
// without the fcm capability, so a later cumulative ack confirms it as not
// delivered even if an earlier session had marked it dispatched.
//
// The queue flag is cleared too, so a later dispatch to a capable session sets
// it 0→1 again and the queue_dispatched trigger restores the history flag.
func (s *Store) MarkFCMSkipped(ctx context.Context, device string, seq int64) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE queue SET dispatched=0 WHERE device=? AND seq=? AND op='fcm'", device, seq); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE history SET dispatched=0 WHERE device=? AND seq=? AND op='fcm' AND acked IS NULL", device, seq)
		return err
	})
}

// FCMCreds returns the decrypted credentials and generation for a device.
func (s *Store) FCMCreds(ctx context.Context, device string) (androidID string, token uint64, generation int64, err error) {
	var ct, nonce []byte
	var enabled int
	err = s.db.QueryRowContext(ctx, "SELECT enabled,android_id,token_cipher,token_nonce,generation FROM fcm_devices WHERE device=?", device).
		Scan(&enabled, &androidID, &ct, &nonce, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, 0, ErrFCMNotEnabled
	}
	if err != nil {
		return "", 0, 0, err
	}
	if enabled == 0 || len(ct) == 0 {
		return "", 0, 0, ErrFCMNotEnabled
	}
	token, err = s.openToken(device, androidID, ct, nonce)
	return androidID, token, generation, err
}

func (s *Store) GetFCMDevice(ctx context.Context, device string) (FCMDevice, error) {
	d := FCMDevice{Device: device}
	var ct []byte
	var lastCheckin sql.NullInt64
	var enabled int
	err := s.db.QueryRowContext(ctx, "SELECT enabled,android_id,token_cipher,generation,last_checkin,updated_at FROM fcm_devices WHERE device=?", device).
		Scan(&enabled, &d.AndroidID, &ct, &d.Generation, &lastCheckin, &d.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return FCMDevice{Device: device}, nil
	}
	if err != nil {
		return FCMDevice{}, err
	}
	d.Enabled = enabled != 0
	d.HasCreds = len(ct) > 0
	d.LastCheckin = lastCheckin.Int64
	return d, nil
}

// ListFCMEnabled returns the devices that have an enabled, usable credential;
// the manager connects one MCS client per entry on startup.
func (s *Store) ListFCMEnabled(ctx context.Context) ([]FCMDevice, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT device,android_id,generation,coalesce(last_checkin,0),updated_at FROM fcm_devices WHERE enabled=1 AND token_cipher IS NOT NULL ORDER BY device")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FCMDevice
	for rows.Next() {
		d := FCMDevice{Enabled: true, HasCreds: true}
		if err := rows.Scan(&d.Device, &d.AndroidID, &d.Generation, &d.LastCheckin, &d.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListFCMDevices returns every device holding FCM credentials, enabled or
// paused, for the admin pages.
func (s *Store) ListFCMDevices(ctx context.Context) ([]FCMDevice, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT device,enabled,android_id,generation,coalesce(last_checkin,0),updated_at FROM fcm_devices WHERE token_cipher IS NOT NULL ORDER BY device")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FCMDevice
	for rows.Next() {
		d := FCMDevice{HasCreds: true}
		var enabled int
		if err := rows.Scan(&d.Device, &enabled, &d.AndroidID, &d.Generation, &d.LastCheckin, &d.UpdatedAt); err != nil {
			return nil, err
		}
		d.Enabled = enabled != 0
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) SetFCMEnabled(ctx context.Context, device string, enabled bool, now int64) error {
	v := 0
	if enabled {
		v = 1
	}
	return requireRow(s.db.ExecContext(ctx, "UPDATE fcm_devices SET enabled=?, updated_at=? WHERE device=?", v, now, device))
}

func (s *Store) SetFCMCheckin(ctx context.Context, device string, now int64) error {
	_, err := s.db.ExecContext(ctx, "UPDATE fcm_devices SET last_checkin=? WHERE device=?", now, device)
	return err
}

// DeleteFCM removes all FCM state for a device: credentials, dedup ids, allow
// list, stats, and any queued FCM payloads.
func (s *Store) DeleteFCM(ctx context.Context, device string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			"DELETE FROM fcm_devices WHERE device=?",
			"DELETE FROM fcm_persistent_ids WHERE device=?",
			"DELETE FROM fcm_allow WHERE device=?",
			"DELETE FROM fcm_stats WHERE device=?",
			"DELETE FROM queue WHERE device=? AND op='fcm'",
		} {
			if _, err := tx.ExecContext(ctx, q, device); err != nil {
				return err
			}
		}
		return nil
	})
}

// --- allow / block list ---

type FCMAllowEntry struct {
	Pkg           string `json:"pkg"`
	Allowed       bool   `json:"allowed"`
	AllPriorities bool   `json:"all_priorities"`
}

// FCMAllowed reports whether a package should be relayed and whether non-high
// priority messages are permitted. Default (no row): relayed, high-only.
func (s *Store) FCMAllowed(ctx context.Context, device, pkg string) (allowed, allPriorities bool, err error) {
	var a, ap int
	err = s.db.QueryRowContext(ctx, "SELECT allowed,all_priorities FROM fcm_allow WHERE device=? AND pkg=?", device, pkg).Scan(&a, &ap)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return a != 0, ap != 0, nil
}

func (s *Store) SetFCMAllow(ctx context.Context, device, pkg string, allowed, allPriorities bool) error {
	a, ap := 0, 0
	if allowed {
		a = 1
	}
	if allPriorities {
		ap = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO fcm_allow(device,pkg,allowed,all_priorities) VALUES(?,?,?,?)
		ON CONFLICT(device,pkg) DO UPDATE SET allowed=excluded.allowed, all_priorities=excluded.all_priorities`, device, pkg, a, ap)
	return err
}

func (s *Store) ListFCMAllow(ctx context.Context, device string) ([]FCMAllowEntry, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT pkg,allowed,all_priorities FROM fcm_allow WHERE device=? ORDER BY pkg", device)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FCMAllowEntry
	for rows.Next() {
		var e FCMAllowEntry
		var a, ap int
		if err := rows.Scan(&e.Pkg, &a, &ap); err != nil {
			return nil, err
		}
		e.Allowed, e.AllPriorities = a != 0, ap != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- received-id dedup ---

// FCMReceivedIDs returns recent persistent ids to report in a LoginRequest so
// the server does not redeliver messages we already handled.
func (s *Store) FCMReceivedIDs(ctx context.Context, device string, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT persistent_id FROM fcm_persistent_ids WHERE device=? ORDER BY received_at DESC LIMIT ?", device, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// --- stats ---

func fcmBump(ctx context.Context, tx *sql.Tx, device, pkg string, now int64, field string) error {
	bucket := now / 3600000 * 3600000 // hourly bucket, ms
	// field is an internal constant, never user input.
	q := fmt.Sprintf(`INSERT INTO fcm_stats(device,pkg,bucket,%s) VALUES(?,?,?,1)
		ON CONFLICT(device,pkg,bucket) DO UPDATE SET %s=%s+1`, field, field, field)
	_, err := tx.ExecContext(ctx, q, device, pkg, bucket)
	return err
}

// FCMCountFiltered records a message that was consumed+acked but not relayed.
func (s *Store) FCMCountFiltered(ctx context.Context, device, pkg string, now int64) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return fcmBump(ctx, tx, device, pkg, now, "filtered") })
}

type FCMAppStat struct {
	Pkg       string `json:"pkg"`
	Recv      int64  `json:"recv"`
	Delivered int64  `json:"delivered"`
	Failed    int64  `json:"failed"`
	Filtered  int64  `json:"filtered"`
}

// FCMStats returns per-package counters over the last 24 hours.
func (s *Store) FCMStats(ctx context.Context, device string, now int64) ([]FCMAppStat, error) {
	since := now - 24*3600000
	rows, err := s.db.QueryContext(ctx, `SELECT pkg,sum(recv),sum(delivered),sum(failed),sum(filtered)
		FROM fcm_stats WHERE device=? AND bucket>=? GROUP BY pkg ORDER BY sum(recv) DESC`, device, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FCMAppStat
	for rows.Next() {
		var a FCMAppStat
		if err := rows.Scan(&a.Pkg, &a.Recv, &a.Delivered, &a.Failed, &a.Filtered); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// FCMTotals is one device's counters summed over the last 24 hours.
type FCMTotals struct {
	Recv      int64 `json:"recv"`
	Delivered int64 `json:"delivered"`
	Failed    int64 `json:"failed"`
	Filtered  int64 `json:"filtered"`
}

// FCMDeviceTotals returns 24-hour counters per device.
func (s *Store) FCMDeviceTotals(ctx context.Context, now int64) (map[string]FCMTotals, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT device,sum(recv),sum(delivered),sum(failed),sum(filtered)
		FROM fcm_stats WHERE bucket>=? GROUP BY device`, now-24*3600000)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]FCMTotals{}
	for rows.Next() {
		var device string
		var t FCMTotals
		if err := rows.Scan(&device, &t.Recv, &t.Delivered, &t.Failed, &t.Filtered); err != nil {
			return nil, err
		}
		out[device] = t
	}
	return out, rows.Err()
}

// FCMHour is one hourly bucket of relayed FCM messages across all devices.
type FCMHour struct {
	T         int64 `json:"t"`
	Recv      int64 `json:"recv"`
	Delivered int64 `json:"delivered"`
	Failed    int64 `json:"failed"`
}

// FCMSeries returns 24 hourly buckets starting at start (ms, hour-aligned).
func (s *Store) FCMSeries(ctx context.Context, start int64) ([24]FCMHour, error) {
	var hours [24]FCMHour
	const step = 3600000
	for i := range hours {
		hours[i].T = start + int64(i)*step
	}
	rows, err := s.db.QueryContext(ctx, `SELECT bucket,sum(recv),sum(delivered),sum(failed) FROM fcm_stats
		WHERE bucket>=? AND bucket<? GROUP BY bucket`, start, start+24*step)
	if err != nil {
		return hours, err
	}
	defer rows.Close()
	for rows.Next() {
		var h FCMHour
		if err := rows.Scan(&h.T, &h.Recv, &h.Delivered, &h.Failed); err != nil {
			return hours, err
		}
		if i := (h.T - start) / step; i >= 0 && i < 24 {
			hours[i] = h
		}
	}
	return hours, rows.Err()
}

// --- enqueue ---

// EnqueueFCM persists a relayed FCM message for one device, reusing the normal
// seq/ack/delivery queue. It deduplicates by persistent id (returning
// duplicate=true when already handled), keeps an FCM-only collapse namespace
// and quota, and records a recv stat. The caller wakes the device session.
func (s *Store) EnqueueFCM(ctx context.Context, device string, m protocol.Message, persistentID string, now, expires int64, limit int) (seq int64, duplicate bool, err error) {
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		var enabled int
		e := tx.QueryRowContext(ctx, "SELECT enabled FROM fcm_devices WHERE device=?", device).Scan(&enabled)
		if errors.Is(e, sql.ErrNoRows) || (e == nil && enabled == 0) {
			return ErrFCMNotEnabled
		}
		if e != nil {
			return e
		}
		if persistentID != "" {
			r, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO fcm_persistent_ids(device,persistent_id,received_at) VALUES(?,?,?)", device, persistentID, now)
			if e != nil {
				return e
			}
			if n, _ := r.RowsAffected(); n == 0 {
				duplicate = true
				return nil
			}
		}
		if e := tx.QueryRowContext(ctx, `INSERT INTO devices(id,seq) VALUES(?,1)
			ON CONFLICT(id) DO UPDATE SET seq=seq+1 RETURNING seq`, device).Scan(&seq); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "DELETE FROM queue WHERE device=? AND expires<=?", device, now); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO history(device,seq,ts,pkg,message_id,op,collapse_id,user_id)
			VALUES(?,?,?,?,?,?,?,?)`, device, seq, now, m.To, m.MessageID, "fcm", m.CollapseID, m.UserID); e != nil {
			return e
		}
		if e := fcmBump(ctx, tx, device, m.To, now, "recv"); e != nil {
			return e
		}
		if expires <= now {
			return nil // immediate-only or already expired: recorded, not queued
		}
		queueCollapse := ""
		if m.CollapseID != "" {
			queueCollapse = fcmCollapsePrefix + m.CollapseID
			if _, e := tx.ExecContext(ctx, "DELETE FROM queue WHERE device=? AND pkg=? AND op='fcm' AND collapse_id=?", device, m.To, queueCollapse); e != nil {
				return e
			}
		}
		data, e := json.Marshal(m)
		if e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO queue(device,seq,ts,expires,pkg,collapse_id,message,op) VALUES(?,?,?,?,?,?,?,'fcm')",
			device, seq, now, expires, m.To, queueCollapse, data); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `DELETE FROM queue WHERE device=? AND op='fcm' AND seq IN
			(SELECT seq FROM queue WHERE device=? AND op='fcm' ORDER BY seq DESC LIMIT -1 OFFSET ?)`, device, device, limit)
		return e
	})
	return seq, duplicate, err
}

// FCMCleanup prunes dedup ids older than the retention window and caps the set
// per device so a LoginRequest stays small.
func (s *Store) FCMCleanup(ctx context.Context, now int64, retainMs int64, cap int) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM fcm_persistent_ids WHERE received_at < ?", now-retainMs); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM fcm_persistent_ids WHERE rowid IN
			(SELECT rowid FROM (SELECT rowid, ROW_NUMBER() OVER (PARTITION BY device ORDER BY received_at DESC) AS rn
			 FROM fcm_persistent_ids) WHERE rn > ?)`, cap); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM fcm_stats WHERE bucket < ?", now-7*24*3600000)
		return err
	})
}
