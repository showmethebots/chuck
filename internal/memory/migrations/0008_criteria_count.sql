-- How many AC-n criteria an issue's body listed when chuck last read it, for
-- the dashboard. A sub-issue has no intake verdict of its own to count them.
-- Display only: the criteria that count are items.criteria, taken at approval.
ALTER TABLE items ADD COLUMN criteria_count INTEGER NOT NULL DEFAULT 0;
