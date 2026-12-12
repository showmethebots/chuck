package memory

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A database at 0006, with an item that transitions, runs and
// review_findings reference, must come through 0007's rebuild of items
// with every row and reference intact and foreign keys back on.
func TestOpenUpgrades0006DatabaseWithRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{`CREATE TABLE schema_migrations (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`}
	for _, m := range migrations {
		if strings.HasSuffix(m, "0007_builders.sql") {
			break
		}
		b, err := migrationFS.ReadFile(m)
		if err != nil {
			t.Fatal(err)
		}
		stmts = append(stmts, string(b), fmt.Sprintf(`INSERT INTO schema_migrations VALUES ('%s', 'x')`, m))
	}
	stmts = append(stmts,
		`INSERT INTO repos (owner, name, installation_id, app_owner) VALUES ('showmethebots', 'demos', 7, 'showmethebots')`,
		`INSERT INTO items (repo_id, kind, number, title, state, state_since, escalated_from, pending_stage, created_at, updated_at)
			VALUES (1, 'pr', 13, 'Add it', 'needs-human', '2026-12-01T00:00:00.000000Z', 'sweep', 'sweep', '2026-11-30T00:00:00.000000Z', '2026-12-01T00:00:00.000000Z')`,
		`INSERT INTO transitions (item_id, to_state, input_kind, actor, created_at) VALUES (1, 'needs-human', 'tick', 'chuck', 'x')`,
		fmt.Sprintf(`INSERT INTO runs (item_id, stage, attempt, status, image, model, credential, prompt, schema_name, ref, token_hash, created_at, deadline_at)
			VALUES (1, 'review', 1, 'finished', 'i', 'm', 'api_key', 'p', 's', 'r', '%s', '2026-12-01T00:00:00.000000Z', '2026-12-01T00:00:00.000000Z')`, HashToken("t")),
		`INSERT INTO review_findings (run_id, item_id, comment_url, body_sha256, created_at) VALUES (1, 1, 'u', '`+strings.Repeat("a", 64)+`', 'x')`,
	)
	for _, st := range stmts {
		if _, err := raw.ExecContext(ctx, st); err != nil {
			t.Fatalf("%.60s: %v", st, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s := openTemp(t, path)
	defer func() { _ = s.Close() }()
	it, err := s.ItemByID(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if it.Kind != KindPR || it.Number != 13 || it.Title != "Add it" || it.State != "needs-human" ||
		it.EscalatedFrom != "sweep" || it.PendingStage != "sweep" || it.Builder != "" || !it.NudgedAt.IsZero() || it.Criteria != "" {
		t.Fatalf("item after 0007 = %+v", it)
	}
	run, err := s.RunByID(ctx, 1)
	if err != nil || run.BaseRef != "" || run.Stage != "review" {
		t.Fatalf("run after 0007 = %+v, %v", run, err)
	}
	var fk int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&fk); err != nil || fk != 0 {
		t.Errorf("foreign key violations = %d, %v", fk, err)
	}
	var on int
	if err := s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&on); err != nil || on != 1 {
		t.Errorf("foreign_keys = %d, %v; want 1 after the migration", on, err)
	}
	// The references still point at the rebuilt table: a row naming a
	// missing item is refused.
	if _, err := s.db.Exec(`INSERT INTO transitions (item_id, to_state, input_kind, actor, created_at) VALUES (99, 'x', 'tick', 'chuck', 'x')`); err == nil {
		t.Error("transition for a missing item accepted")
	}
	var idx int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'items_state'`).Scan(&idx); err != nil || idx != 1 {
		t.Errorf("items_state index = %d, %v", idx, err)
	}
}

// A migration marked foreign-keys-off that leaves a dangling reference is
// refused and rolled back, and foreign keys are back on afterwards.
func TestForeignKeysOffMigrationMustPassTheCheck(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	err := s.apply(ctx, "9999_bad.sql", foreignKeysOff+
		`INSERT INTO transitions (item_id, to_state, input_kind, actor, created_at) VALUES (42, 'x', 'tick', 'chuck', 'x');`)
	if err == nil || !strings.Contains(err.Error(), "foreign key check") {
		t.Fatalf("apply = %v, want a foreign key check failure", err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM transitions`).Scan(&n); err != nil || n != 0 {
		t.Errorf("transitions = %d, %v; want the migration rolled back", n, err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE name = '9999_bad.sql'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("bad migration recorded: %d, %v", n, err)
	}
	var on int
	if err := s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&on); err != nil || on != 1 {
		t.Errorf("foreign_keys = %d, %v; want 1", on, err)
	}
}

func TestBuilderStatesAndColumns(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	repo := seedRepo(t, s)
	issue := seedIssue(t, s, repo, 5, "unstaffed")
	pr := seedIssue(t, s, repo, 6, "ready")
	if _, err := s.Commit(ctx, t0, Change{ItemID: pr, From: "ready", To: "changes-requested", EscalatedFrom: "", InputKind: "tick", Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Commit(ctx, t0, Change{ItemID: issue, From: "unstaffed", To: "needs-human", EscalatedFrom: "unstaffed", InputKind: "tick", Actor: "chuck"}); err != nil {
		t.Fatalf("escalate from unstaffed: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE items SET builder = 'tinker', criteria = '- AC-1: it works', nudged_at = ? WHERE id = ?`, ts(t0), pr); err != nil {
		t.Fatal(err)
	}
	it, err := s.ItemByID(ctx, pr)
	if err != nil || it.Builder != "tinker" || it.Criteria != "- AC-1: it works" || !it.NudgedAt.Equal(t0) {
		t.Fatalf("item = %+v, %v", it, err)
	}
	if _, err := s.db.Exec(`UPDATE items SET builder = '' WHERE id = ?`, pr); err == nil {
		t.Error("empty builder accepted")
	}

	// A same-state row keeps the nudge; any change of state clears it. The
	// builder and the criteria stay.
	if _, err := s.Commit(ctx, t0.Add(time.Hour), Change{ItemID: pr, From: "changes-requested", To: "changes-requested", InputKind: "tick", Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	if it, _ = s.ItemByID(ctx, pr); !it.NudgedAt.Equal(t0) {
		t.Errorf("nudged_at after a same-state row = %v, want %v", it.NudgedAt, t0)
	}
	if _, err := s.Commit(ctx, t0.Add(2*time.Hour), Change{ItemID: pr, From: "changes-requested", To: "review", PendingStage: "review", InputKind: "webhook", Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	if it, _ = s.ItemByID(ctx, pr); !it.NudgedAt.IsZero() || it.Builder != "tinker" || it.Criteria == "" {
		t.Errorf("after a change of state: %+v; want nudged_at cleared, builder and criteria kept", it)
	}

	run, err := s.InsertRun(ctx, Run{ItemID: pr, Stage: "review", Status: "launching", Image: "i", Model: "m", Credential: "api_key",
		Prompt: "p", SchemaName: "s", Ref: "abc", BaseRef: "main", TokenHash: HashToken("r"), DeadlineAt: t0.Add(time.Hour)}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.RunByID(ctx, run.ID); err != nil || got.BaseRef != "main" {
		t.Errorf("run base_ref = %q, %v; want main", got.BaseRef, err)
	}
}

// Issue #73: a change that assigns a builder writes items.builder, and a
// later change with none leaves it.
func TestCommitAssignsABuilder(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	repo := seedRepo(t, s)
	id := seedIssue(t, s, repo, 5, "ready")
	if _, err := s.Commit(ctx, t0, Change{ItemID: id, From: "ready", To: "building", Builder: "tinker", InputKind: "tick", Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	if it, err := s.ItemByID(ctx, id); err != nil || it.Builder != "tinker" {
		t.Fatalf("builder = %q, %v; want tinker", it.Builder, err)
	}
	if _, err := s.Commit(ctx, t0.Add(time.Hour), Change{ItemID: id, From: "building", To: "needs-human", EscalatedFrom: "building", InputKind: "tick", Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	if it, _ := s.ItemByID(ctx, id); it.Builder != "tinker" {
		t.Errorf("builder = %q after a change naming none; want tinker kept", it.Builder)
	}
}

// Nudged sets nudged_at on a row that keeps the state, and is ignored on
// a change of state, which clears it as any change of state does.
func TestCommitNudged(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	repo := seedRepo(t, s)
	pr := seedIssue(t, s, repo, 6, "changes-requested")
	at := t0.Add(7 * time.Hour)
	if _, err := s.Commit(ctx, at, Change{ItemID: pr, From: "changes-requested", To: "changes-requested",
		Nudged: true, InputKind: "tick", Actor: "chuck", Reason: "nudge"}); err != nil {
		t.Fatal(err)
	}
	it, err := s.ItemByID(ctx, pr)
	if err != nil || !it.NudgedAt.Equal(at) || it.State != "changes-requested" {
		t.Fatalf("after a nudge: %+v, %v; want nudged_at %v", it, err, at)
	}
	since := it.StateSince
	// A plain same-state row keeps the nudge and the stale clock.
	if _, err := s.Commit(ctx, at.Add(time.Hour), Change{ItemID: pr, From: "changes-requested", To: "changes-requested",
		InputKind: "tick", Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	if it, _ = s.ItemByID(ctx, pr); !it.NudgedAt.Equal(at) || !it.StateSince.Equal(since) {
		t.Errorf("after a same-state row: nudged_at %v, state_since %v; want %v, %v", it.NudgedAt, it.StateSince, at, since)
	}
	if _, err := s.Commit(ctx, at.Add(2*time.Hour), Change{ItemID: pr, From: "changes-requested", To: "needs-human",
		EscalatedFrom: "changes-requested", Nudged: true, InputKind: "tick", Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	if it, _ = s.ItemByID(ctx, pr); !it.NudgedAt.IsZero() {
		t.Errorf("Nudged on a change of state set nudged_at = %v; want it cleared", it.NudgedAt)
	}
}
