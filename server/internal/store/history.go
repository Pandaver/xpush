package store

import (
	"context"
	"database/sql"
	"time"
)

const historyDays = 7

type HistoryFilter struct {
	Device, State, Package string
	// Source is "api" (pushes and recalls), "fcm" (relayed FCM) or "" (all).
	Source string
}

type HistoryPage struct {
	Items         []Recent `json:"items"`
	Total         int64    `json:"total"`
	Page          int64    `json:"page"`
	Size          int      `json:"size"`
	Packages      []string `json:"packages"`
	RetentionDays int      `json:"retention_days"`
}

// Use the same queue snapshot and expiry time for both the state filter and the displayed state.
const recentRows = `(SELECT h.message_id,h.op,h.recall_result,h.device,h.seq,h.ts,h.pkg,
 CASE WHEN h.op='fcm' THEN NULL WHEN h.token_id=0 THEN '后台' ELSE t.name END AS token,
 CASE WHEN h.recall_result IN ('removed','recalled') THEN 'recalled'
 WHEN h.acked IS NOT NULL THEN CASE WHEN coalesce(h.result,'')='' THEN 'delivered' ELSE 'failed' END
 WHEN q.expires>? THEN 'pending' ELSE 'dropped' END AS state,coalesce(h.result,'') AS result,
 CASE WHEN h.acked IS NOT NULL THEN max(0,h.acked-h.ts) END AS latency
 FROM history h LEFT JOIN queue q USING(device,seq) LEFT JOIN api_tokens t ON t.id=h.token_id)`

func (f HistoryFilter) source(now time.Time) (string, []any) {
	query := " FROM " + recentRows + " WHERE ts>=?"
	args := []any{now.UnixMilli(), now.Add(-historyDays * 24 * time.Hour).UnixMilli()}
	if f.Device != "" {
		query += " AND device=?"
		args = append(args, f.Device)
	}
	if f.State != "" {
		query += " AND state=?"
		args = append(args, f.State)
	}
	if f.Package != "" {
		query += " AND pkg=?"
		args = append(args, f.Package)
	}
	switch f.Source {
	case "api":
		query += " AND coalesce(op,'')<>'fcm'"
	case "fcm":
		query += " AND op='fcm'"
	}
	return query, args
}

func historyItems(ctx context.Context, tx *sql.Tx, now time.Time, f HistoryFilter, size int, offset int64) ([]Recent, error) {
	source, args := f.source(now)
	rows, err := tx.QueryContext(ctx, "SELECT *"+source+" ORDER BY ts DESC,seq DESC,device LIMIT ? OFFSET ?", append(args, size, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Recent{}
	for rows.Next() {
		var r Recent
		if err := rows.Scan(&r.ID, &r.Op, &r.RecallResult, &r.Device, &r.Seq, &r.TS, &r.Package, &r.Token, &r.State, &r.Result, &r.Latency); err != nil {
			return nil, err
		}
		items = append(items, r)
	}
	return items, rows.Err()
}

func (s *Store) ListHistory(ctx context.Context, now time.Time, f HistoryFilter, page, size int64) (HistoryPage, error) {
	page = max(1, page)
	if size < 1 {
		size = 20
	}
	size = min(size, 100)
	out := HistoryPage{Items: []Recent{}, Packages: []string{}, Page: page, Size: int(size), RetentionDays: historyDays}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		source, args := f.source(now)
		if err := tx.QueryRowContext(ctx, "SELECT count(*)"+source, args...).Scan(&out.Total); err != nil {
			return err
		}
		if out.Total > 0 && page-1 <= (out.Total-1)/size {
			var err error
			out.Items, err = historyItems(ctx, tx, now, f, int(size), (page-1)*size)
			if err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT pkg FROM history WHERE ts>=? AND pkg<>'' ORDER BY pkg`, now.Add(-historyDays*24*time.Hour).UnixMilli())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var pkg string
			if err := rows.Scan(&pkg); err != nil {
				return err
			}
			out.Packages = append(out.Packages, pkg)
		}
		return rows.Err()
	})
	return out, err
}
