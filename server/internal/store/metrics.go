package store

import (
	"context"
	"database/sql"
	"time"
)

func (s *Store) Heartbeat(ctx context.Context, device string, at int64, interval *int64) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO devices(id,seq,last_heartbeat) VALUES(?,0,?)
			ON CONFLICT(id) DO UPDATE SET last_heartbeat=excluded.last_heartbeat`, device, at); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO heartbeats VALUES(?,?,?)", device, at, interval)
		return err
	})
}

type DeviceStatus struct {
	ID             string   `json:"id"`
	Online         bool     `json:"online"`
	ConnectedSince *int64   `json:"connected_since"`
	LastHeartbeat  *int64   `json:"last_heartbeat"`
	Heartbeats     int64    `json:"heartbeats_24h"`
	AvgInterval    *float64 `json:"avg_interval_ms"`
	Pending        int64    `json:"pending"`
}

func (s *Store) Device(ctx context.Context, id string, now time.Time) (DeviceStatus, error) {
	d := DeviceStatus{ID: id}
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT last_heartbeat FROM devices WHERE id=?),
		(SELECT count(*) FROM queue WHERE device=? AND expires>?),
		count(*),avg(interval_ms) FROM heartbeats WHERE device=? AND ts>=?`,
		id, id, now.UnixMilli(), id, now.Add(-24*time.Hour).UnixMilli()).Scan(&d.LastHeartbeat, &d.Pending, &d.Heartbeats, &d.AvgInterval)
	return d, err
}

type Stats struct {
	Sent      int64            `json:"sent"`
	Delivered int64            `json:"delivered"`
	Failures  map[string]int64 `json:"failures"`
	Latency   struct {
		P50 *int64 `json:"p50"`
		P95 *int64 `json:"p95"`
		Max *int64 `json:"max"`
	} `json:"latency_ms"`
}

func (s *Store) Stats(ctx context.Context, now time.Time) (Stats, error) {
	out := Stats{Failures: map[string]int64{}}
	cutoff := now.Add(-24 * time.Hour).UnixMilli()
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM history WHERE ts>=?", cutoff).Scan(&out.Sent); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT result,count(*) FROM history WHERE acked>=? GROUP BY result", cutoff)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var reason string
			var count int64
			if err := rows.Scan(&reason, &count); err != nil {
				return err
			}
			if reason == "" {
				out.Delivered = count
			} else {
				out.Failures[reason] = count
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if out.Delivered == 0 {
			return nil
		}
		return tx.QueryRowContext(ctx, `WITH ranked AS (
			SELECT max(0,acked-ts) AS ms,row_number() OVER (ORDER BY acked-ts) AS rank
			FROM history WHERE acked>=? AND result='')
			SELECT max(CASE WHEN rank=? THEN ms END),max(CASE WHEN rank=? THEN ms END),max(ms) FROM ranked`,
			cutoff, (out.Delivered+1)/2, (out.Delivered*95+99)/100).Scan(&out.Latency.P50, &out.Latency.P95, &out.Latency.Max)
	})
	return out, err
}
