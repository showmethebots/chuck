-- What a person did with a Try it card (#179): chuck's inbox asks them to
-- go and try a feature or a finished plan once it ships, and their press,
-- I checked it or Skip, clears the card. Keyed by the item the card stood
-- for (the issue, or a plan's parent); the first press stands. Nothing
-- here reaches GitHub.
CREATE TABLE tryouts (
	item_id    INTEGER PRIMARY KEY REFERENCES items (id),
	outcome    TEXT NOT NULL CHECK (outcome IN ('checked', 'skipped')),
	user_id    INTEGER NOT NULL,
	login      TEXT NOT NULL CHECK (login <> ''),
	decided_at TEXT NOT NULL
);
