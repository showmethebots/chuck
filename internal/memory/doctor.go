package memory

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Doctor is doctor's last report on a repo from chuck's server (#168), for
// the repo's page.
type Doctor struct {
	RepoID     int64
	ReportJSON string
	CheckedAt  time.Time
}

// SaveDoctor records a repo's report in place of the one before.
func (s *Store) SaveDoctor(ctx context.Context, d Doctor) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO repo_doctor (repo_id, report, checked_at) VALUES (?, ?, ?)
		ON CONFLICT (repo_id) DO UPDATE SET report = excluded.report, checked_at = excluded.checked_at`,
		d.RepoID, d.ReportJSON, ts(d.CheckedAt))
	return err
}

// DoctorOf is a repo's last report, if there is one.
func (s *Store) DoctorOf(ctx context.Context, repoID int64) (Doctor, bool, error) {
	d := Doctor{RepoID: repoID}
	var at string
	err := s.db.QueryRowContext(ctx, `SELECT report, checked_at FROM repo_doctor WHERE repo_id = ?`, repoID).Scan(&d.ReportJSON, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return Doctor{}, false, nil
	}
	if err != nil {
		return Doctor{}, false, err
	}
	if d.CheckedAt, err = parseTS(at); err != nil {
		return Doctor{}, false, err
	}
	return d, true, nil
}
