package memory

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Warden is what chuck's warden said of one head of a pull request that
// changes the kernel (#200). It is shadow: shown on the dashboard, read by
// nothing that decides.
type Warden struct {
	ItemID     int64
	HeadSHA    string
	BaseRef    string
	CharterSHA string // the charter's blob sha; "" when there was none
	Version    int    // warden.Version that made it
	Verdict    string
	ModelState string
	Calls      int     // paid calls made for this head
	CostUSD    float64 // what they cost, a call still out at its most
	ReportJSON string
	CheckedAt  time.Time
	AfterState string // what followed the merge; "" until it is known
	MergeSHA   string
}

const wardenCols = `item_id, head_sha, base_ref, charter_sha, version, verdict, model_state, calls, cost_usd, report_json, checked_at, after_state, merge_sha`

// SaveWarden records a report for a head, replacing an older one for the
// same head. w holds the head's whole count of calls and their cost, so a
// caller that makes the report again must carry them over.
func (s *Store) SaveWarden(ctx context.Context, w Warden) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO warden (item_id, head_sha, base_ref, charter_sha, version, verdict, model_state, calls, cost_usd, report_json, checked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (item_id, head_sha) DO UPDATE SET base_ref = excluded.base_ref, charter_sha = excluded.charter_sha,
			version = excluded.version, verdict = excluded.verdict, model_state = excluded.model_state, calls = excluded.calls,
			cost_usd = excluded.cost_usd, report_json = excluded.report_json, checked_at = excluded.checked_at`,
		w.ItemID, w.HeadSHA, w.BaseRef, w.CharterSHA, w.Version, w.Verdict, w.ModelState, w.Calls, w.CostUSD, w.ReportJSON, ts(w.CheckedAt))
	return err
}

// SetWardenAfter records what followed on a head's report.
func (s *Store) SetWardenAfter(ctx context.Context, itemID int64, head, after, mergeSHA string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE warden SET after_state = ?, merge_sha = ? WHERE item_id = ? AND head_sha = ?`,
		after, mergeSHA, itemID, head)
	return err
}

// WardenOf is the report for one head of an item, if there is one.
func (s *Store) WardenOf(ctx context.Context, itemID int64, head string) (Warden, bool, error) {
	return s.wardenRow(ctx, `SELECT `+wardenCols+` FROM warden WHERE item_id = ? AND head_sha = ?`, itemID, head)
}

// LatestWarden is the newest report on an item, whatever its head.
func (s *Store) LatestWarden(ctx context.Context, itemID int64) (Warden, bool, error) {
	return s.wardenRow(ctx, `SELECT `+wardenCols+` FROM warden WHERE item_id = ? ORDER BY checked_at DESC, rowid DESC LIMIT 1`, itemID)
}

// WardenPending are a repo's newest reports whose outcome is not known yet,
// by item: the PRs still open, and those whose merge chuck still watches.
func (s *Store) WardenPending(ctx context.Context, repoID int64) (map[int64]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT w.item_id, w.head_sha, w.after_state FROM warden w JOIN items i ON i.id = w.item_id
		WHERE i.repo_id = ? ORDER BY w.checked_at, w.rowid`, repoID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var head, after string
		if err := rows.Scan(&id, &head, &after); err != nil {
			return nil, err
		}
		if delete(out, id); after == "" { // a newer report replaces an older
			out[id] = head
		}
	}
	return out, rows.Err()
}

// WardenSpend is what the warden's calls have cost since a time. A head's
// cost counts at its newest report, so a report made again in a new month
// counts there whole: the cap errs towards less.
func (s *Store) WardenSpend(ctx context.Context, since time.Time) (float64, error) {
	var usd float64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(cost_usd), 0) FROM warden WHERE checked_at >= ?`, ts(since)).Scan(&usd)
	return usd, err
}

func (s *Store) wardenRow(ctx context.Context, q string, args ...any) (Warden, bool, error) {
	var w Warden
	var at string
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&w.ItemID, &w.HeadSHA, &w.BaseRef, &w.CharterSHA, &w.Version, &w.Verdict,
		&w.ModelState, &w.Calls, &w.CostUSD, &w.ReportJSON, &at, &w.AfterState, &w.MergeSHA)
	if errors.Is(err, sql.ErrNoRows) {
		return Warden{}, false, nil
	}
	if err != nil {
		return Warden{}, false, err
	}
	if w.CheckedAt, err = parseTS(at); err != nil {
		return Warden{}, false, err
	}
	return w, true, nil
}
