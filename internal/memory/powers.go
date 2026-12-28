package memory

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Powers is what chuck's powers check said of one head of a pull request
// (#196). It is shadow: shown on the dashboard, read by nothing that
// decides.
type Powers struct {
	ItemID     int64
	HeadSHA    string
	CharterSHA string // the charter's blob sha; "" when there was none
	Scanner    int    // powers.Version that made it
	Verdict    string
	ReportJSON string
	CheckedAt  time.Time
}

// SavePowers records a report for a head, replacing an older one for the
// same head (made against another charter or by another scanner).
func (s *Store) SavePowers(ctx context.Context, p Powers) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO powers (item_id, head_sha, charter_sha, scanner, verdict, report_json, checked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (item_id, head_sha) DO UPDATE SET charter_sha = excluded.charter_sha, scanner = excluded.scanner,
			verdict = excluded.verdict, report_json = excluded.report_json, checked_at = excluded.checked_at`,
		p.ItemID, p.HeadSHA, p.CharterSHA, p.Scanner, p.Verdict, p.ReportJSON, ts(p.CheckedAt))
	return err
}

// PowersOf is the report for one head of an item, if there is one.
func (s *Store) PowersOf(ctx context.Context, itemID int64, head string) (Powers, bool, error) {
	return s.powersRow(ctx, `SELECT item_id, head_sha, charter_sha, scanner, verdict, report_json, checked_at
		FROM powers WHERE item_id = ? AND head_sha = ?`, itemID, head)
}

// LatestPowers is the newest report on an item, whatever its head.
func (s *Store) LatestPowers(ctx context.Context, itemID int64) (Powers, bool, error) {
	return s.powersRow(ctx, `SELECT item_id, head_sha, charter_sha, scanner, verdict, report_json, checked_at
		FROM powers WHERE item_id = ? ORDER BY checked_at DESC, rowid DESC LIMIT 1`, itemID)
}

func (s *Store) powersRow(ctx context.Context, q string, args ...any) (Powers, bool, error) {
	var p Powers
	var at string
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&p.ItemID, &p.HeadSHA, &p.CharterSHA, &p.Scanner, &p.Verdict, &p.ReportJSON, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return Powers{}, false, nil
	}
	if err != nil {
		return Powers{}, false, err
	}
	if p.CheckedAt, err = parseTS(at); err != nil {
		return Powers{}, false, err
	}
	return p, true, nil
}
