-- Answers a person sent chuck from the dashboard (#134), as chuck itself
-- appended them to the issue body with that person's token. Intake is given
-- these, in order, as the answers that count: an "## Answer from" section in
-- the body that is not one of them is body text anyone could have written.
CREATE TABLE answers (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	item_id    INTEGER NOT NULL REFERENCES items (id),
	user_id    INTEGER NOT NULL,
	login      TEXT NOT NULL CHECK (login <> ''),
	body       TEXT NOT NULL CHECK (body <> ''),
	created_at TEXT NOT NULL
);
CREATE INDEX answers_item ON answers (item_id);
