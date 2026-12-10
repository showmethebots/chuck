-- chuck:foreign-keys-off
--
-- Builders build, chuck reviews and delivers (#73; the delivery loop spec,
-- "Data model" and "States").
--
-- items gains the assigned builder, its nudge and the issue body as
-- approved, and its state CHECKs widen to 'unstaffed' and
-- 'changes-requested'. SQLite cannot alter a CHECK, so items is rebuilt.
-- transitions, runs and review_findings reference items, so the runner
-- applies this file with foreign keys off and runs PRAGMA foreign_key_check
-- before it commits (the first line above asks for that).
--
-- The build and sweep values stay allowed: the loop still writes them
-- until a later part of #73 removes those stages, and rows written before
-- then must still load afterwards.
--
-- runs is additive-only, so it only gains a column with a default.

CREATE TABLE items_new (
	id             INTEGER PRIMARY KEY AUTOINCREMENT,
	repo_id        INTEGER NOT NULL REFERENCES repos (id),
	kind           TEXT NOT NULL CHECK (kind IN ('issue', 'pr')),
	number         INTEGER NOT NULL CHECK (number > 0),
	title          TEXT NOT NULL DEFAULT '',
	-- For a PR: the issue number it serves.
	issue_number   INTEGER CHECK (issue_number IS NULL OR (kind = 'pr' AND issue_number > 0)),
	-- For a ratchet issue: the issue number it covers.
	ratchet_of     INTEGER CHECK (ratchet_of IS NULL OR (kind = 'issue' AND ratchet_of > 0)),
	state          TEXT NOT NULL CHECK (state IN (
		'intake', 'awaiting-approval', 'needs-human', 'ready', 'unstaffed', 'building', 'in-pr',
		'review', 'changes-requested', 'sweep', 'awaiting-merge', 'merging', 'merged', 'validating',
		'awaiting-prod-approval', 'promoting', 'done', 'closed')),
	state_since    TEXT NOT NULL,
	-- The state a needs-human item re-queues to.
	escalated_from TEXT CHECK (escalated_from IS NULL OR escalated_from IN (
		'intake', 'awaiting-approval', 'ready', 'unstaffed', 'building', 'in-pr',
		'review', 'changes-requested', 'sweep', 'awaiting-merge', 'merging', 'merged', 'validating',
		'awaiting-prod-approval', 'promoting')),
	pending_stage  TEXT CHECK (pending_stage IS NULL OR pending_stage IN (
		'intake', 'build', 'review', 'sweep', 'validate')),
	created_at     TEXT NOT NULL,
	updated_at     TEXT NOT NULL,
	-- The builder chuck assigned, by its name in config/chuck.yaml.
	builder        TEXT CHECK (builder IS NULL OR builder <> ''),
	-- When chuck nudged the builder in this state. Cleared on any change of state.
	nudged_at      TEXT,
	-- The issue body as approved. After approval the criteria are this, never the live issue.
	criteria       TEXT,
	UNIQUE (repo_id, kind, number)
);

INSERT INTO items_new
	(id, repo_id, kind, number, title, issue_number, ratchet_of, state, state_since,
	 escalated_from, pending_stage, created_at, updated_at)
SELECT id, repo_id, kind, number, title, issue_number, ratchet_of, state, state_since,
	escalated_from, pending_stage, created_at, updated_at
FROM items;

DROP TABLE items;
ALTER TABLE items_new RENAME TO items;
CREATE INDEX items_state ON items (repo_id, state, state_since);

-- review: the PR's base branch when the review launched.
ALTER TABLE runs ADD COLUMN base_ref TEXT NOT NULL DEFAULT '';
