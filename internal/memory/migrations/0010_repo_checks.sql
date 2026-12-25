-- What the Repos page last read about each repo the chuck-setup App can see
-- (#140). Rows belong to the person whose sign-in read them: another person
-- may not be able to see those repos. result 'unread' is a repo the last
-- refresh could not read, so it shows no earlier result.
CREATE TABLE repo_checks (
	user_id    INTEGER NOT NULL,
	owner      TEXT NOT NULL COLLATE NOCASE CHECK (owner <> ''),
	name       TEXT NOT NULL COLLATE NOCASE CHECK (name <> ''),
	merge_gate TEXT NOT NULL,
	loop_state TEXT NOT NULL,
	builders   TEXT NOT NULL,
	result     TEXT NOT NULL CHECK (result IN ('pass', 'miss', 'review', 'unread')),
	report     TEXT NOT NULL,
	checked_at TEXT NOT NULL,
	PRIMARY KEY (user_id, owner, name)
);
