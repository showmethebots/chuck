-- The stack preset a refresh guessed from a repo's root files (#141).
ALTER TABLE repo_checks ADD COLUMN stack TEXT NOT NULL DEFAULT '';
