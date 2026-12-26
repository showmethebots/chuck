package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// CheckUnread is a RepoCheck the last refresh could not read.
const CheckUnread = "unread"

// RepoCheck is what a refresh saved about one repo (#140).
type RepoCheck struct {
	Owner, Name string
	MergeGate   string
	LoopState   string
	Builders    []string
	// Result is "pass", "miss", "review" or CheckUnread.
	Result string
	// Report is doctor's report as JSON, empty when unread.
	Report string
	// Stack is the stack preset guessed from the repo's root files, "" when
	// they were not read.
	Stack     string
	CheckedAt time.Time
}

// SaveRepoChecks saves one refresh by userID. A finished refresh replaces
// everything the person saved, so a repo they no longer see goes. One that
// did not finish saves what it read and marks every other saved repo unread.
func (s *Store) SaveRepoChecks(ctx context.Context, userID int64, checks []RepoCheck, finished bool, at time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		q := `DELETE FROM repo_checks WHERE user_id = ?`
		args := []any{userID}
		if !finished {
			q = `UPDATE repo_checks SET merge_gate = '', loop_state = '', builders = '[]',
				result = 'unread', report = '', stack = '', checked_at = ? WHERE user_id = ?`
			args = []any{ts(at), userID}
		}
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
		for _, c := range checks {
			if err := saveRepoCheck(ctx, tx, userID, c, at); err != nil {
				return err
			}
		}
		return nil
	})
}

const repoCheckColumns = `owner, name, merge_gate, loop_state, builders, result, report, stack, checked_at`

// RepoChecks lists what userID's refreshes saved, by owner and name.
func (s *Store) RepoChecks(ctx context.Context, userID int64) ([]RepoCheck, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+repoCheckColumns+` FROM repo_checks
		WHERE user_id = ? ORDER BY owner, name`, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RepoCheck
	for rows.Next() {
		c, err := scanRepoCheck(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// RepoCheck is userID's saved check of one repo, or ErrNotFound.
func (s *Store) RepoCheck(ctx context.Context, userID int64, owner, name string) (RepoCheck, error) {
	c, err := scanRepoCheck(s.db.QueryRowContext(ctx, `SELECT `+repoCheckColumns+` FROM repo_checks
		WHERE user_id = ? AND owner = ? AND name = ?`, userID, owner, name))
	if errors.Is(err, sql.ErrNoRows) {
		return RepoCheck{}, ErrNotFound
	}
	return c, err
}

func scanRepoCheck(row interface{ Scan(...any) error }) (RepoCheck, error) {
	var c RepoCheck
	var builders, at string
	if err := row.Scan(&c.Owner, &c.Name, &c.MergeGate, &c.LoopState, &builders, &c.Result, &c.Report, &c.Stack, &at); err != nil {
		return RepoCheck{}, err
	}
	if err := json.Unmarshal([]byte(builders), &c.Builders); err != nil {
		return RepoCheck{}, err
	}
	var err error
	c.CheckedAt, err = parseTS(at)
	return c, err
}

// SaveRepoCheck saves userID's reading of one repo, leaving the rest as the
// last refresh saved them (#142).
func (s *Store) SaveRepoCheck(ctx context.Context, userID int64, c RepoCheck, at time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		// The stored key is the name as GitHub spelled it; one read by another
		// spelling replaces it.
		if _, err := tx.ExecContext(ctx, `DELETE FROM repo_checks
			WHERE user_id = ? AND lower(owner) = lower(?) AND lower(name) = lower(?)`, userID, c.Owner, c.Name); err != nil {
			return err
		}
		return saveRepoCheck(ctx, tx, userID, c, at)
	})
}

func saveRepoCheck(ctx context.Context, tx *sql.Tx, userID int64, c RepoCheck, at time.Time) error {
	builders, err := json.Marshal(c.Builders)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO repo_checks
		(user_id, owner, name, merge_gate, loop_state, builders, result, report, stack, checked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		userID, c.Owner, c.Name, c.MergeGate, c.LoopState, string(builders), c.Result, c.Report, c.Stack, ts(at))
	return err
}
