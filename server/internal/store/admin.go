package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"image/png"
	"time"
)

type IconInfo struct {
	Name   string `json:"name"`
	SHA    string `json:"sha"`
	Bytes  int    `json:"bytes"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

func (s *Store) Icons(ctx context.Context) ([]IconInfo, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT n.name,i.sha,length(i.png),i.png FROM icon_names n JOIN icons i ON i.sha=n.sha ORDER BY n.name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	icons := []IconInfo{}
	for rows.Next() {
		var i IconInfo
		var data []byte
		if err := rows.Scan(&i.Name, &i.SHA, &i.Bytes, &data); err != nil {
			return nil, err
		}
		c, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		i.Width, i.Height = c.Width, c.Height
		icons = append(icons, i)
	}
	return icons, rows.Err()
}

func (s *Store) NamedIcon(ctx context.Context, name string) (data []byte, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT png FROM icons JOIN icon_names USING(sha) WHERE name=?", name).Scan(&data)
	return
}

func (s *Store) DeleteIcon(ctx context.Context, name string) error {
	return requireRow(s.db.ExecContext(ctx, "DELETE FROM icon_names WHERE name=?", name))
}

const SessionLifetime = 30 * 24 * time.Hour

type AdminSession struct {
	Hash, OldHash, IP, Agent, Tag string
	Created                       time.Time
	Method                        string
	PasskeyID                     *int64
}

func (session AdminSession) insert(ctx context.Context, tx *sql.Tx) error {
	if session.OldHash != "" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM admin_sessions WHERE hash=?", session.OldHash); err != nil {
			return err
		}
	}
	if session.Method == "" {
		session.Method = "password"
	}
	now := session.Created
	_, err := tx.ExecContext(ctx, `INSERT INTO admin_sessions(hash,created_at,expires_at,last_seen_at,ip,user_agent,pw_tag,method,passkey_id) VALUES(?,?,?,?,?,?,?,?,?)`, session.Hash, now.UnixMilli(), now.Add(SessionLifetime).UnixMilli(), now.UnixMilli(), session.IP, session.Agent, session.Tag, session.Method, session.PasskeyID)
	return err
}

func (s *Store) StartSession(ctx context.Context, session AdminSession) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return session.insert(ctx, tx) })
}

func (s *Store) AdminPasswordHash(ctx context.Context) (string, error) {
	var encoded string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key='admin_password_hash'").Scan(&encoded)
	return encoded, err
}

var ErrPasswordSet = errors.New("admin password already set")

func (s *Store) SetAdminPassword(ctx context.Context, encoded string, setup bool, session AdminSession) error {
	return s.AdminTransaction(ctx, func(a *AdminTx) error { return a.SetPassword(encoded, setup, &session) })
}

func (a *AdminTx) SetPassword(encoded string, setup bool, session *AdminSession) error {
	tx, ctx := a.tx, a.ctx
	if setup {
		err := requireRow(tx.ExecContext(ctx, "INSERT INTO meta(key,value) VALUES('admin_password_hash',?) ON CONFLICT(key) DO NOTHING", encoded))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPasswordSet
		}
		if err != nil {
			return err
		}
	} else {
		if err := requireRow(tx.ExecContext(ctx, "UPDATE meta SET value=? WHERE key='admin_password_hash'", encoded)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM admin_sessions"); err != nil {
			return err
		}
	}
	if session == nil {
		return nil
	}
	return session.insert(ctx, tx)
}

func (s *Store) ResetAdminPassword(ctx context.Context) (hasFactors bool, err error) {
	err = s.AdminTransaction(ctx, func(a *AdminTx) error {
		// Take the write lock before reading status so SQLite can honor busy_timeout.
		if _, err := a.tx.ExecContext(ctx, `DELETE FROM meta WHERE key='admin_password_hash'; DELETE FROM admin_sessions`); err != nil {
			return err
		}
		enabled, keys, err := a.FactorStatus()
		hasFactors = enabled || keys > 0
		return err
	})
	return
}

func (s *Store) Session(ctx context.Context, hash, tag string, now time.Time) (bool, error) {
	var seen int64
	err := s.db.QueryRowContext(ctx, "SELECT last_seen_at FROM admin_sessions WHERE hash=? AND pw_tag=? AND expires_at>?", hash, tag, now.UnixMilli()).Scan(&seen)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err == nil && seen <= now.Add(-time.Minute).UnixMilli() {
		_, err = s.db.ExecContext(ctx, "UPDATE admin_sessions SET last_seen_at=? WHERE hash=? AND last_seen_at<=?", now.UnixMilli(), hash, now.Add(-time.Minute).UnixMilli())
	}
	return err == nil, err
}

func (s *Store) EndSession(ctx context.Context, hash string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM admin_sessions WHERE hash=?", hash)
	return err
}

type Hour struct {
	Removed   int64 `json:"removed"`
	T         int64 `json:"t"`
	Sent      int64 `json:"sent"`
	Delivered int64 `json:"delivered"`
	Failed    int64 `json:"failed"`
}
type Recent struct {
	ID           *string `json:"id,omitempty"`
	Op           *string `json:"op,omitempty"`
	RecallResult string  `json:"recall_result"`
	Device       string  `json:"device"`
	Seq          int64   `json:"seq"`
	TS           int64   `json:"ts"`
	Package      *string `json:"pkg"`
	Token        *string `json:"token"`
	State        string  `json:"state"`
	Result       string  `json:"result"`
	Latency      *int64  `json:"latency_ms"`
}

func (s *Store) History(ctx context.Context, now time.Time) (hours [24]Hour, recent []Recent, size int64, err error) {
	start := now.UTC().Truncate(time.Hour).Add(-23 * time.Hour).UnixMilli()
	step := time.Hour.Milliseconds()
	end := start + 24*step
	for i := range hours {
		hours[i].T = start + int64(i)*step
	}
	recent = []Recent{}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, "SELECT page_count*page_size FROM pragma_page_count(), pragma_page_size()").Scan(&size); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT bucket,sum(sent),sum(delivered),sum(failed),sum(removed) FROM (
 SELECT (ts-?)/? AS bucket,sum(recall_result<>'removed') AS sent,0 AS delivered,0 AS failed,sum(recall_result='removed') AS removed FROM history WHERE ts>=? AND ts<? GROUP BY bucket
 UNION ALL SELECT (acked-?)/? AS bucket,0,count(CASE WHEN coalesce(result,'')='' THEN 1 END),count(CASE WHEN result<>'' THEN 1 END),0
 FROM history WHERE acked>=? AND acked<? GROUP BY bucket) GROUP BY bucket`, start, step, start, end, start, step, start, end)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var idx int
			var h Hour
			if err := rows.Scan(&idx, &h.Sent, &h.Delivered, &h.Failed, &h.Removed); err != nil {
				return err
			}
			if idx >= 0 && idx < len(hours) {
				h.T = hours[idx].T
				hours[idx] = h
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		events, err := tx.QueryContext(ctx, `SELECT h.message_id,h.op,h.recall_result,h.device,h.seq,h.ts,h.pkg,CASE WHEN h.token_id=0 THEN '后台' ELSE t.name END,
 CASE WHEN h.recall_result IN ('removed','recalled') THEN 'recalled'
 WHEN h.acked IS NOT NULL THEN CASE WHEN coalesce(h.result,'')='' THEN 'delivered' ELSE 'failed' END
 WHEN q.expires>? THEN 'pending' ELSE 'dropped' END,coalesce(h.result,''),
 CASE WHEN h.acked IS NOT NULL THEN max(0,h.acked-h.ts) END
 FROM history h LEFT JOIN queue q USING(device,seq) LEFT JOIN api_tokens t ON t.id=h.token_id
 ORDER BY h.ts DESC,h.device ASC,h.seq DESC LIMIT 30`, now.UnixMilli())
		if err != nil {
			return err
		}
		defer events.Close()
		for events.Next() {
			var r Recent
			if err := events.Scan(&r.ID, &r.Op, &r.RecallResult, &r.Device, &r.Seq, &r.TS, &r.Package, &r.Token, &r.State, &r.Result, &r.Latency); err != nil {
				return err
			}
			recent = append(recent, r)
		}
		return events.Err()
	})
	return
}
