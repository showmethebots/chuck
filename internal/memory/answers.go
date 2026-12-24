package memory

import (
	"context"
	"time"
)

// Answer is one answer a person sent chuck from the dashboard (#134), as
// chuck appended it to the issue with their token.
type Answer struct {
	ID        int64
	ItemID    int64
	UserID    int64
	Login     string
	Body      string
	CreatedAt time.Time
}

// InsertAnswer records an answer chuck wrote to an issue as the person.
func (s *Store) InsertAnswer(ctx context.Context, a Answer, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO answers (item_id, user_id, login, body, created_at)
		VALUES (?, ?, ?, ?, ?)`, a.ItemID, a.UserID, a.Login, a.Body, ts(at))
	return err
}

// Answers lists an item's dashboard answers, oldest first.
func (s *Store) Answers(ctx context.Context, itemID int64) ([]Answer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, item_id, user_id, login, body, created_at
		FROM answers WHERE item_id = ? ORDER BY id`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Answer
	for rows.Next() {
		var a Answer
		var at string
		if err := rows.Scan(&a.ID, &a.ItemID, &a.UserID, &a.Login, &a.Body, &at); err != nil {
			return nil, err
		}
		if a.CreatedAt, err = parseTS(at); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
