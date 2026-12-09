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

type ClientInfo struct {
	Version string `json:"version"`
	Brand   string `json:"brand"`
	Model   string `json:"model"`
	Android string `json:"android"`
	SDK     *int   `json:"sdk"`
	Root    string `json:"root"`
	SeenAt  int64  `json:"seen_at"`
}

func (s *Store) ReportClient(ctx context.Context, device string, c ClientInfo) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO devices(id,seq,client_version,client_brand,client_model,client_android,client_sdk,client_root,client_seen_at)
        VALUES(?,0,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET client_version=excluded.client_version,client_brand=excluded.client_brand,
        client_model=excluded.client_model,client_android=excluded.client_android,client_sdk=excluded.client_sdk,
        client_root=excluded.client_root,client_seen_at=excluded.client_seen_at`, device, c.Version, c.Brand, c.Model, c.Android, c.SDK, c.Root, c.SeenAt)
	return err
}

type DeviceStatus struct {
	Client         *ClientInfo `json:"client"`
	Name           string      `json:"name"`
	ID             string      `json:"id"`
	Online         bool        `json:"online"`
	ConnectedSince *int64      `json:"connected_since"`
	LastHeartbeat  *int64      `json:"last_heartbeat"`
	Heartbeats     int64       `json:"heartbeats_24h"`
	AvgInterval    *float64    `json:"avg_interval_ms"`
	Pending        int64       `json:"pending"`
	// PendingFCM is the part of Pending that is relayed FCM (e.g. waiting for a heartbeat).
	PendingFCM int64 `json:"pending_fcm"`
}

type Stats struct {
	Removed   int64            `json:"removed"`
	Sent      int64            `json:"sent"`
	Delivered int64            `json:"delivered"`
	Failures  map[string]int64 `json:"failures"`
	Latency   struct {
		P50 *int64 `json:"p50"`
		P95 *int64 `json:"p95"`
		Max *int64 `json:"max"`
	} `json:"latency_ms"`
}

// apiOnly limits a history query to pushes sent through the API or the admin
// page; relayed FCM messages have their own counters (fcm_stats).
const apiOnly = "coalesce(op,'')<>'fcm'"

// Stats summarizes API pushes over the last 24 hours.
func (s *Store) Stats(ctx context.Context, now time.Time) (Stats, error) {
	out := Stats{Failures: map[string]int64{}}
	cutoff := now.Add(-24 * time.Hour).UnixMilli()
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE recall_result<>'removed'),
			count(*) FILTER (WHERE recall_result='removed') FROM history WHERE ts>=? AND `+apiOnly, cutoff).Scan(&out.Sent, &out.Removed); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT coalesce(result,''),count(*) FROM history WHERE acked>=? AND "+apiOnly+" GROUP BY coalesce(result,'')", cutoff)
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
			FROM history WHERE acked>=? AND coalesce(result,'')='' AND `+apiOnly+`)
			SELECT max(CASE WHEN rank=? THEN ms END),max(CASE WHEN rank=? THEN ms END),max(ms) FROM ranked`,
			cutoff, (out.Delivered+1)/2, (out.Delivered*95+99)/100).Scan(&out.Latency.P50, &out.Latency.P95, &out.Latency.Max)
	})
	return out, err
}
