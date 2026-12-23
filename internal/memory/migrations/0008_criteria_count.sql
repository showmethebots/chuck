-- How many AC-n criteria an issue's body listed, and the tests its Supersedes
-- lines named, when chuck last read it, for the dashboard. A sub-issue has no
-- intake verdict of its own to take them from.
-- Display only: the criteria that count are items.criteria, taken at approval.
ALTER TABLE items ADD COLUMN criteria_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE items ADD COLUMN superseded TEXT NOT NULL DEFAULT ''; -- one "#N AC-n" a line
