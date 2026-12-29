-- What doctor last said of a repo when chuck's server ran it before
-- assigning work (#168): one row a repo, replaced by each run, for the
-- repo's page. Read with chuck's App token, so unlike repo_checks it is
-- nobody's own. report holds doctor.Report as JSON. Nothing decides from
-- it: an assignment reads the run itself.
CREATE TABLE repo_doctor (
	repo_id    INTEGER PRIMARY KEY REFERENCES repos (id),
	report     TEXT NOT NULL,
	checked_at TEXT NOT NULL
);
