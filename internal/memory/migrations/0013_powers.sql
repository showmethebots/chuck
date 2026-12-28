-- What chuck's powers check (#196) said of each head of a pull request:
-- what the change can newly do, and whether the repo's charter grants it.
-- Shadow: the dashboard shows it, and nothing that decides an item's
-- state reads it. report_json holds powers.Report, names and paths from
-- the PR's files, never a builder's prose.
CREATE TABLE powers (
	item_id     INTEGER NOT NULL REFERENCES items (id),
	head_sha    TEXT NOT NULL CHECK (head_sha <> ''),
	charter_sha TEXT NOT NULL DEFAULT '',
	scanner     INTEGER NOT NULL,
	verdict     TEXT NOT NULL,
	report_json TEXT NOT NULL,
	checked_at  TEXT NOT NULL,
	PRIMARY KEY (item_id, head_sha)
);
