package powers

import (
	"regexp"
	"strings"
)

// migration judges a change to a migration file. A migration that shipped
// (it exists on the base) is history: editing, renaming or removing it is
// destructive. In the added SQL, anything that loses or writes data is
// named (a written row could be an approval no person gave),
// except a table rebuild: SQLite (D1) changes a table by creating a new
// one, copying every row into it, dropping the old and renaming the new.
// Only a copy of every column (SELECT * into no column list) counts: a
// rebuild that copies a column list is how SQLite drops a column, so it is
// named as one to check.
func (s *scan) migration(c Change) {
	switch c.Status {
	case "removed":
		s.add(Finding{Kind: KindDestructive, What: c.Path, File: c.Path, Note: "removes a migration that already shipped"})
		return
	case "renamed":
		s.add(Finding{Kind: KindDestructive, What: c.PreviousPath, File: c.Path, Note: "renames a migration that already shipped"})
	case "modified", "changed":
		s.add(Finding{Kind: KindDestructive, What: c.Path, File: c.Path, Note: "edits a migration that already shipped"})
	}
	if c.Patch == "" {
		if c.Status != "renamed" {
			s.add(Finding{Kind: KindUnread, What: c.Path, File: c.Path, Note: "GitHub showed no diff for this migration"})
		}
		return
	}
	var added []string
	first := 0
	for _, l := range patchLines(c.Patch) {
		if l.op == '+' {
			if first == 0 {
				first = l.num
			}
			added = append(added, l.text)
		}
	}
	for _, d := range destructiveSQL(strings.Join(added, "\n")) {
		s.add(Finding{Kind: KindDestructive, What: d.table, File: c.Path, Line: first, Note: d.what})
	}
}

type sqlLoss struct{ what, table string }

const ident = "[\"`\\[]?([A-Za-z_][A-Za-z0-9_$]*(?:\\.[A-Za-z_][A-Za-z0-9_$]*)?)[\"`\\]]?"

var (
	sqlLineComment  = regexp.MustCompile(`--[^\n]*`)
	sqlBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	sqlSpace        = regexp.MustCompile(`\s+`)
	sqlCreate       = regexp.MustCompile(`(?i)^CREATE\s+(?:TEMP(?:ORARY)?\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?` + ident)
	sqlTemp         = regexp.MustCompile(`(?i)^CREATE\s+TEMP`)
	sqlDropTable    = regexp.MustCompile(`(?i)^DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?` + ident)
	sqlAlterDrop    = regexp.MustCompile(`(?i)^ALTER\s+TABLE\s+` + ident + `\s+DROP\b`)
	sqlRenameTable  = regexp.MustCompile(`(?i)^ALTER\s+TABLE\s+` + ident + `\s+RENAME\s+TO\s+` + ident)
	sqlRenameColumn = regexp.MustCompile(`(?i)^ALTER\s+TABLE\s+` + ident + `\s+RENAME\s+(?:COLUMN\s+)?` + ident + `\s+TO\b`)
	sqlTruncate     = regexp.MustCompile(`(?i)^TRUNCATE\s+(?:TABLE\s+)?` + ident)
	sqlDelete       = regexp.MustCompile(`(?i)^DELETE\s+FROM\s+` + ident)
	sqlUpdate       = regexp.MustCompile(`(?i)^UPDATE\s+(?:OR\s+\w+\s+)?` + ident + `(?:\s+(?:AS\s+)?[A-Za-z_][A-Za-z0-9_]*)?\s+SET\b`)
	sqlInsert       = regexp.MustCompile(`(?i)^(?:INSERT|REPLACE)\s+(?:OR\s+\w+\s+)?INTO\s+` + ident)
	sqlTrigger      = regexp.MustCompile(`(?i)^CREATE\s+(?:TEMP(?:ORARY)?\s+)?TRIGGER\s+(?:IF\s+NOT\s+EXISTS\s+)?` + ident)
	sqlIfNotExists  = regexp.MustCompile(`(?i)^CREATE\s+(?:TEMP(?:ORARY)?\s+)?TABLE\s+IF\s+NOT\s+EXISTS\b`)
	sqlWith         = regexp.MustCompile(`(?i)^WITH\b`)
	sqlWithWrite    = regexp.MustCompile(`(?i)\b(?:INSERT|REPLACE)\s+(?:OR\s+\w+\s+)?INTO\s+` + ident + `|\bUPDATE\s+(?:OR\s+\w+\s+)?` + ident + `|\bDELETE\s+FROM\s+` + ident)
	sqlWhere        = regexp.MustCompile(`(?i)\b(?:WHERE|LIMIT|JOIN)\b`)
	// A rebuild's copy is exactly one of these, with nothing after the old
	// table's name: every row of every column, or every row of a column
	// list (named to check). OR IGNORE, GROUP BY, EXCEPT and the like can
	// lose rows, so they are not a rebuild.
	sqlCopyAll  = regexp.MustCompile(`(?i)^INSERT\s+INTO\s+` + ident + `\s+SELECT\s+\*\s+FROM\s+` + ident + `$`)
	sqlCopyList = regexp.MustCompile(`(?i)^INSERT\s+INTO\s+` + ident + `\s*(?:\([^()]*\)\s*)?SELECT\s+[^()]*?\s+FROM\s+` + ident + `$`)
)

func norm(t string) string { return strings.ToLower(strings.Trim(t, "\"`[]")) }

// destructiveSQL lists what a migration's SQL loses or writes, judging
// each statement in order.
func destructiveSQL(sql string) []sqlLoss {
	sql = sqlBlockComment.ReplaceAllString(sql, " ")
	sql = sqlLineComment.ReplaceAllString(sql, " ")
	var stmts []string
	for _, st := range strings.Split(sql, ";") {
		if st = strings.TrimSpace(sqlSpace.ReplaceAllString(st, " ")); st != "" {
			stmts = append(stmts, st)
		}
	}
	// What the file does as a whole: which table takes which name, and which
	// tables it drops.
	takes := map[string]string{} // new table -> the name it is renamed to
	drops := map[string]bool{}
	for _, st := range stmts {
		if m := sqlRenameTable.FindStringSubmatch(st); m != nil {
			takes[norm(m[1])] = norm(m[2])
		}
		if m := sqlDropTable.FindStringSubmatch(st); m != nil {
			drops[norm(m[1])] = true
		}
	}
	// created are tables an earlier statement made, fresh (not IF NOT
	// EXISTS, which may name a table that already holds rows).
	created := map[string]bool{}
	temp := map[string]bool{} // those gone when the connection closes
	// The rebuilds under way: the one copy an earlier statement made into
	// each new table, and the last one made of each old table. Only
	// statements already read count, so a drop is excused by a copy before
	// it, never by one after it, and only once.
	type rebuild struct {
		old   string
		whole bool // every column, not a column list
	}
	into, of := map[string]*rebuild{}, map[string]*rebuild{}
	// own says whether writing to t touches only rows this migration made:
	// t is new and never takes the name of a table the file drops (a
	// rebuild's new table must hold only what the copy put there).
	own := func(t string) bool { return created[t] && (takes[t] == "" || !drops[takes[t]]) }
	var out []sqlLoss
	for _, st := range stmts {
		switch {
		case sqlCreate.MatchString(st):
			if t := norm(sqlCreate.FindStringSubmatch(st)[1]); !sqlIfNotExists.MatchString(st) {
				created[t], temp[t] = true, sqlTemp.MatchString(st)
			}
		case sqlTrigger.MatchString(st):
			out = append(out, sqlLoss{"adds a trigger, which writes on its own", norm(sqlTrigger.FindStringSubmatch(st)[1])})
		case sqlDropTable.MatchString(st):
			t := norm(sqlDropTable.FindStringSubmatch(st)[1])
			r := of[t]
			switch {
			case own(t) || r != nil && r.whole:
			case r != nil:
				out = append(out, sqlLoss{"rebuilds a table copying a column list: check it keeps every column", t})
			default:
				out = append(out, sqlLoss{"drops a table", t})
			}
			delete(of, t)
			delete(created, t)
			if r := into[t]; r != nil { // its copy goes with it
				if of[r.old] == r {
					delete(of, r.old)
				}
				delete(into, t)
			}
		case sqlRenameTable.MatchString(st):
			m := sqlRenameTable.FindStringSubmatch(st)
			from, to := norm(m[1]), norm(m[2])
			if r := into[from]; r == nil || r.old != to {
				out = append(out, sqlLoss{"renames a table", from})
			}
			delete(created, from)
			delete(into, from)
		case sqlRenameColumn.MatchString(st):
			out = append(out, sqlLoss{"renames a column", norm(sqlRenameColumn.FindStringSubmatch(st)[1])})
		case sqlAlterDrop.MatchString(st):
			out = append(out, sqlLoss{"drops a column or constraint", norm(sqlAlterDrop.FindStringSubmatch(st)[1])})
		case sqlTruncate.MatchString(st):
			out = append(out, sqlLoss{"empties a table", norm(sqlTruncate.FindStringSubmatch(st)[1])})
		case sqlCopyAll.MatchString(st) || sqlCopyList.MatchString(st):
			// A rebuild's own copy is not a write; any other copy is, a
			// second one into the same table too.
			m, whole := sqlCopyAll.FindStringSubmatch(st), true
			if m == nil {
				m, whole = sqlCopyList.FindStringSubmatch(st), false
			}
			switch to, from := norm(m[1]), norm(m[2]); {
			case created[to] && !temp[to] && takes[to] == from && into[to] == nil:
				r := &rebuild{old: from, whole: whole}
				into[to], of[from] = r, r
			case !own(to):
				out = append(out, sqlLoss{"writes rows", to})
			}
		case sqlDelete.MatchString(st):
			if t := norm(sqlDelete.FindStringSubmatch(st)[1]); !own(t) {
				out = append(out, sqlLoss{"deletes rows", t})
			}
		case sqlUpdate.MatchString(st):
			if t := norm(sqlUpdate.FindStringSubmatch(st)[1]); !own(t) {
				if sqlWhere.MatchString(st) {
					out = append(out, sqlLoss{"writes rows", t})
				} else {
					out = append(out, sqlLoss{"rewrites every row", t})
				}
			}
		case sqlInsert.MatchString(st):
			// A row written into a table that already holds data could be
			// an approval no person gave.
			if t := norm(sqlInsert.FindStringSubmatch(st)[1]); !own(t) {
				out = append(out, sqlLoss{"writes rows", t})
			}
		case sqlWith.MatchString(st):
			for _, m := range sqlWithWrite.FindAllStringSubmatch(st, -1) {
				t := norm(m[1] + m[2] + m[3])
				if !own(t) {
					out = append(out, sqlLoss{"writes rows", t})
				}
			}
		}
	}
	return out
}
