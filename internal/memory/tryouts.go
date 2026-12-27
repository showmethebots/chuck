package memory

import (
	"context"
	"time"
)

// Tryout outcomes: what a person pressed on a Try it card (#179).
const (
	TryoutChecked = "checked"
	TryoutSkipped = "skipped"
)

// Tryout is a person's answer to a Try it card.
type Tryout struct {
	ItemID    int64
	Outcome   string
	UserID    int64
	Login     string
	DecidedAt time.Time
}

// RecordTryout records a person's answer to the Try it card of item t.ItemID.
// The first answer stands: recorded reports whether this one was the first.
func (s *Store) RecordTryout(ctx context.Context, t Tryout, at time.Time) (recorded bool, err error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO tryouts (item_id, outcome, user_id, login, decided_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (item_id) DO NOTHING`, t.ItemID, t.Outcome, t.UserID, t.Login, ts(at))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Tryouts returns, by item id, the answers to Try it cards on a repo's items.
func (s *Store) Tryouts(ctx context.Context, repoID int64) (map[int64]Tryout, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.item_id, t.outcome, t.user_id, t.login, t.decided_at
		FROM tryouts t JOIN items i ON i.id = t.item_id WHERE i.repo_id = ?`, repoID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]Tryout{}
	for rows.Next() {
		var t Tryout
		var at string
		if err := rows.Scan(&t.ItemID, &t.Outcome, &t.UserID, &t.Login, &at); err != nil {
			return nil, err
		}
		if t.DecidedAt, err = parseTS(at); err != nil {
			return nil, err
		}
		out[t.ItemID] = t
	}
	return out, rows.Err()
}
