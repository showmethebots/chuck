-- A pull request's description and size as chuck last read them, for its
-- card on the dashboard (#185). The description is the builder's text,
-- shown as text. Display only: the loop decides nothing from them.
ALTER TABLE items ADD COLUMN pr_body TEXT NOT NULL DEFAULT '';
ALTER TABLE items ADD COLUMN pr_additions INTEGER NOT NULL DEFAULT 0;
ALTER TABLE items ADD COLUMN pr_deletions INTEGER NOT NULL DEFAULT 0;
ALTER TABLE items ADD COLUMN pr_files INTEGER NOT NULL DEFAULT 0;
ALTER TABLE items ADD COLUMN pr_commits INTEGER NOT NULL DEFAULT 0;
