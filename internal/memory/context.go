package memory

import "context"

// SetItemTitle records an item's title as GitHub has it. It is display
// text only, so it moves no state and no clock.
func (s *Store) SetItemTitle(ctx context.Context, id int64, title string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE items SET title = ? WHERE id = ?`, title, id)
	return oneRow(res, err)
}

// LatestVerdicts returns, by item id, the verdict of each item's newest
// finished run of stage in a repo.
func (s *Store) LatestVerdicts(ctx context.Context, repoID int64, stage string) (map[int64]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.item_id, r.verdict_json
		FROM runs r JOIN items i ON i.id = r.item_id
		WHERE i.repo_id = ? AND r.stage = ? AND r.status = ? AND r.verdict_json IS NOT NULL
		ORDER BY r.id`, repoID, stage, RunFinished)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var v string
		if err := rows.Scan(&id, &v); err != nil {
			return nil, err
		}
		out[id] = v
	}
	return out, rows.Err()
}
