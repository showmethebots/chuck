-- What chuck's warden (#200) said of each head of a pull request that
-- changes the kernel. Shadow: the dashboard shows it, and nothing that
-- decides an item's state reads it. report_json holds warden.Report: fixed
-- words, names from the PR's files and the reviewing model's own words,
-- never a builder's prose.
CREATE TABLE warden (
	item_id     INTEGER NOT NULL REFERENCES items (id),
	head_sha    TEXT NOT NULL CHECK (head_sha <> ''),
	base_ref    TEXT NOT NULL,
	charter_sha TEXT NOT NULL DEFAULT '',
	version     INTEGER NOT NULL,
	verdict     TEXT NOT NULL,
	model_state TEXT NOT NULL,
	-- calls counts the paid calls made for this head, and cost_usd adds
	-- them up; a call still out counts at its most.
	calls       INTEGER NOT NULL DEFAULT 0,
	cost_usd    REAL NOT NULL DEFAULT 0 CHECK (cost_usd >= 0),
	report_json TEXT NOT NULL,
	checked_at  TEXT NOT NULL,
	-- What followed: '' while it is open or its checks still run, else
	-- green, red, closed (never merged), unjudged (merged at another
	-- head) or unknown (its checks did not all finish and pass).
	after_state TEXT NOT NULL DEFAULT '',
	merge_sha   TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (item_id, head_sha)
);
CREATE INDEX warden_checked_at ON warden (checked_at);
