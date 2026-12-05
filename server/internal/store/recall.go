package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"xpush/server/internal/protocol"
)

// A selected frame can race with recall, expiry, collapse, or eviction.
// Only a surviving row may be written, including when replaying after reconnect.
func (s *Store) MarkDispatched(ctx context.Context, device string, seq, now int64) (bool, error) {
	r, err := s.db.ExecContext(ctx, "UPDATE queue SET dispatched=1 WHERE device=? AND seq=? AND expires>?", device, seq, now)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n != 0, err
}

type RecallReceipt struct {
	ID       string            `json:"id"`
	Devices  map[string]string `json:"devices"`
	Commands Receipt           `json:"-"`
}

type recallTarget struct {
	device, pkg, collapse, previous                  string
	seq                                              int64
	user                                             int
	pending, dispatched, failed, collapsed, replaced bool
}

func (t recallTarget) result() string {
	switch {
	case t.failed:
		return "not_delivered"
	case t.replaced && (t.pending || t.dispatched || t.collapsed):
		return "replaced"
	case t.dispatched:
		return "recalled"
	case t.pending:
		return "removed"
	default:
		return "not_delivered"
	}
}

func recallTargets(ctx context.Context, tx *sql.Tx, id string, packages []string, now time.Time) ([]recallTarget, error) {
	rows, err := tx.QueryContext(ctx, `SELECT h.device,h.seq,h.pkg,h.user_id,h.collapse_id,h.recall_result,
		coalesce(q.expires>?,0), h.dispatched OR h.acked IS NOT NULL,
		h.acked IS NOT NULL AND coalesce(h.result,'')<>'', h.collapsed,
		h.replaced OR (h.collapse_id<>'' AND EXISTS (
			SELECT 1 FROM history n LEFT JOIN queue nq USING(device,seq)
			WHERE n.device=h.device AND n.pkg=h.pkg AND n.collapse_id=h.collapse_id
			  AND n.collapse_id<>'' AND n.op='post' AND n.seq>h.seq AND coalesce(n.result,'')=''
			  AND (nq.expires>? OR n.dispatched OR n.acked IS NOT NULL))),
		max(coalesce(h.acked,h.ts),coalesce(h.recalled_at,h.ts))
		FROM history h LEFT JOIN queue q USING(device,seq) WHERE h.message_id=? AND h.op='post'`,
		now.UnixMilli(), now.UnixMilli(), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []recallTarget
	var retained bool
	cutoff := now.Add(-7 * 24 * time.Hour).UnixMilli()
	for rows.Next() {
		var t recallTarget
		var lastEvent int64
		if err := rows.Scan(&t.device, &t.seq, &t.pkg, &t.user, &t.collapse, &t.previous,
			&t.pending, &t.dispatched, &t.failed, &t.collapsed, &t.replaced, &lastEvent); err != nil {
			return nil, err
		}
		if len(packages) > 0 && !slices.Contains(packages, t.pkg) {
			return nil, sql.ErrNoRows
		}
		retained = retained || t.pending || lastEvent >= cutoff
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !retained {
		return nil, sql.ErrNoRows
	}
	return targets, nil
}

func (s *Store) Recall(ctx context.Context, id string, auth TokenAuth, now time.Time, limit int) (RecallReceipt, error) {
	res := RecallReceipt{ID: id, Devices: map[string]string{}, Commands: Receipt{ID: uuid(), Seqs: map[string]int64{}}}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		targets, err := recallTargets(ctx, tx, id, auth.Packages, now)
		if err != nil {
			return err
		}
		for _, t := range targets {
			if t.previous != "" {
				res.Devices[t.device] = t.previous
				continue
			}
			result := t.result()
			if _, err := tx.ExecContext(ctx, "DELETE FROM queue WHERE device=? AND seq=?", t.device, t.seq); err != nil {
				return err
			}
			if result == "recalled" {
				m := protocol.Message{Op: "cancel", To: t.pkg, UserID: t.user, CollapseID: t.collapse}
				if t.collapse == "" {
					m.Ref = t.seq
				}
				data, err := json.Marshal(m)
				if err != nil {
					return err
				}
				// The original was removed above. Never collapse other queue entries by tag here.
				if err := res.Commands.enqueueDevice(ctx, tx, t.device, auth.ID, m, data, now.UnixMilli(), now.Add(7*24*time.Hour).UnixMilli(), limit, false); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "UPDATE history SET recall_result=?,recalled_at=? WHERE device=? AND seq=?", result, now.UnixMilli(), t.device, t.seq); err != nil {
				return err
			}
			res.Devices[t.device] = result
		}
		return nil
	})
	return res, err
}
