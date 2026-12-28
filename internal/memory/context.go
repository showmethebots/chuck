package memory

import (
	"context"
	"database/sql"
)

// SetItemText records an item's title, criteria count and superseded tests as
// GitHub has them.
// All are display only, so this moves no state and no clock.
func (s *Store) SetItemText(ctx context.Context, id int64, title string, criteria int, superseded string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE items SET title = ?, criteria_count = ?, superseded = ? WHERE id = ?`, title, criteria, superseded, id)
	return oneRow(res, err)
}

// PRText is a pull request's description and the size of its change.
type PRText struct {
	Body                                 string
	Additions, Deletions, Files, Commits int
}

// prBodyMax bounds the description kept, in characters: a card shows
// less, and the rest is on GitHub.
const prBodyMax = 8000

// ClipPRBody is a description as it is kept.
func ClipPRBody(s string) string {
	if r := []rune(s); len(r) > prBodyMax {
		return string(r[:prBodyMax])
	}
	return s
}

// SetPRText records a pull request's description and size as GitHub has
// them (#185). Display only, like SetItemText.
func (s *Store) SetPRText(ctx context.Context, id int64, t PRText) error {
	t.Body = ClipPRBody(t.Body)
	res, err := s.db.ExecContext(ctx, `UPDATE items SET pr_body = ?, pr_additions = ?, pr_deletions = ?, pr_files = ?, pr_commits = ? WHERE id = ?`,
		t.Body, t.Additions, t.Deletions, t.Files, t.Commits, id)
	return oneRow(res, err)
}

// Verdict is what an item's newest run of one stage reported.
type Verdict struct {
	// JSON is "" unless that run finished: an older run's answer is out of
	// date once a newer one has started.
	JSON string
	// Approving means chuck accepted it: it moved the item to
	// awaiting-approval.
	Approving bool
}

// LatestVerdicts returns, by item id, the newest run of stage for every
// item in a repo that has one.
func (s *Store) LatestVerdicts(ctx context.Context, repoID int64, stage string) (map[int64]Verdict, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.item_id,
		CASE WHEN r.status = ? THEN r.verdict_json END,
		EXISTS (SELECT 1 FROM transitions t WHERE t.item_id = r.item_id
			AND t.input_kind = 'verdict' AND t.input_ref = CAST(r.id AS TEXT)
			AND t.to_state = 'awaiting-approval')
		FROM runs r JOIN items i ON i.id = r.item_id
		WHERE i.repo_id = ? AND r.stage = ?
		ORDER BY r.id`, RunFinished, repoID, stage)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]Verdict{}
	for rows.Next() {
		var id int64
		var v sql.NullString
		var approving bool
		if err := rows.Scan(&id, &v, &approving); err != nil {
			return nil, err
		}
		out[id] = Verdict{JSON: v.String, Approving: approving}
	}
	return out, rows.Err()
}

// LatestApprovedVerdicts returns, by item id, the newest finished run of
// stage that chuck accepted (it moved the item to awaiting-approval), for
// every item in a repo that has one. A plan intake reads again (#169) is
// still known by its last accepted split while the new run has none.
func (s *Store) LatestApprovedVerdicts(ctx context.Context, repoID int64, stage string) (map[int64]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.item_id, r.verdict_json
		FROM runs r JOIN items i ON i.id = r.item_id
		WHERE i.repo_id = ? AND r.stage = ? AND r.status = ?
			AND EXISTS (SELECT 1 FROM transitions t WHERE t.item_id = r.item_id
				AND t.input_kind = 'verdict' AND t.input_ref = CAST(r.id AS TEXT)
				AND t.to_state = 'awaiting-approval')
		ORDER BY r.id`, repoID, stage, RunFinished)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var v sql.NullString
		if err := rows.Scan(&id, &v); err != nil {
			return nil, err
		}
		out[id] = v.String
	}
	return out, rows.Err()
}
