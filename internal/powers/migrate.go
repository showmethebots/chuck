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
	sqlDropTable    = regexp.MustCompile(`(?i)^DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?` + ident)
	sqlAlterDrop    = regexp.MustCompile(`(?i)^ALTER\s+TABLE\s+` + ident + `\s+DROP\b`)
	sqlRenameTable  = regexp.MustCompile(`(?i)^ALTER\s+TABLE\s+` + ident + `\s+RENAME\s+TO\s+` + ident)
	sqlRenameColumn = regexp.MustCompile(`(?i)^ALTER\s+TABLE\s+` + ident + `\s+RENAME\s+(?:COLUMN\s+)?` + ident + `\s+TO\b`)
	sqlTruncate     = regexp.MustCompile(`(?i)^TRUNCATE\s+(?:TABLE\s+)?` + ident)
	sqlDelete       = regexp.MustCompile(`(?i)^DELETE\s+FROM\s+` + ident)
	sqlUpdate       = regexp.MustCompile(`(?i)^UPDATE\s+(?:OR\s+\w+\s+)?` + ident + `\s+SET\b`)
	sqlCopy         = regexp.MustCompile(`(?i)^INSERT\s+(?:OR\s+\w+\s+)?INTO\s+` + ident + `\b.*?\bSELECT\b.*?\bFROM\s+` + ident + `(.*)$`)
	sqlCopyAll      = regexp.MustCompile(`(?i)^INSERT\s+(?:OR\s+\w+\s+)?INTO\s+` + ident + `\s+SELECT\s+\*\s+FROM\s+` + ident + `(.*)$`)
	sqlInsert       = regexp.MustCompile(`(?i)^(?:INSERT|REPLACE)\s+(?:OR\s+\w+\s+)?INTO\s+` + ident)
	sqlTrigger      = regexp.MustCompile(`(?i)^CREATE\s+(?:TEMP(?:ORARY)?\s+)?TRIGGER\s+(?:IF\s+NOT\s+EXISTS\s+)?` + ident)
	sqlWhere        = regexp.MustCompile(`(?i)\b(?:WHERE|LIMIT|JOIN)\b`)
)

func norm(t string) string { return strings.ToLower(strings.Trim(t, "\"`[]")) }

// destructiveSQL lists what a migration's SQL loses.
func destructiveSQL(sql string) []sqlLoss {
	sql = sqlBlockComment.ReplaceAllString(sql, " ")
	sql = sqlLineComment.ReplaceAllString(sql, " ")
	var stmts []string
	for _, st := range strings.Split(sql, ";") {
		if st = strings.TrimSpace(sqlSpace.ReplaceAllString(st, " ")); st != "" {
			stmts = append(stmts, st)
		}
	}
	created := map[string]bool{}
	copied := map[string]string{}  // from table -> the table every row and column went to
	partial := map[string]string{} // from table -> a table every row but only some columns went to
	renamed := map[string]string{} // new name -> old name
	for _, st := range stmts {
		if m := sqlCreate.FindStringSubmatch(st); m != nil {
			created[norm(m[1])] = true
		}
		if m := sqlCopyAll.FindStringSubmatch(st); m != nil && !sqlWhere.MatchString(m[3]) {
			copied[norm(m[2])] = norm(m[1])
		} else if m := sqlCopy.FindStringSubmatch(st); m != nil && !sqlWhere.MatchString(m[3]) {
			partial[norm(m[2])] = norm(m[1])
		}
		if m := sqlRenameTable.FindStringSubmatch(st); m != nil {
			renamed[norm(m[2])] = norm(m[1])
		}
	}
	// rebuilt says whether table t was rebuilt: every row copied into a
	// table made here, which then took t's name.
	rebuilt := func(t string, via map[string]string) bool {
		to, ok := via[t]
		return ok && created[to] && renamed[t] == to
	}
	var out []sqlLoss
	for _, st := range stmts {
		switch {
		case sqlDropTable.MatchString(st):
			t := norm(sqlDropTable.FindStringSubmatch(st)[1])
			switch {
			case created[t] || rebuilt(t, copied):
			case rebuilt(t, partial):
				out = append(out, sqlLoss{"rebuilds a table copying a column list: check it keeps every column", t})
			default:
				out = append(out, sqlLoss{"drops a table", t})
			}
		case sqlRenameTable.MatchString(st):
			m := sqlRenameTable.FindStringSubmatch(st)
			from, to := norm(m[1]), norm(m[2])
			if !created[from] || (copied[to] != from && partial[to] != from) {
				out = append(out, sqlLoss{"renames a table", from})
			}
		case sqlRenameColumn.MatchString(st):
			out = append(out, sqlLoss{"renames a column", norm(sqlRenameColumn.FindStringSubmatch(st)[1])})
		case sqlAlterDrop.MatchString(st):
			out = append(out, sqlLoss{"drops a column or constraint", norm(sqlAlterDrop.FindStringSubmatch(st)[1])})
		case sqlTruncate.MatchString(st):
			out = append(out, sqlLoss{"empties a table", norm(sqlTruncate.FindStringSubmatch(st)[1])})
		case sqlDelete.MatchString(st):
			if t := norm(sqlDelete.FindStringSubmatch(st)[1]); !created[t] {
				out = append(out, sqlLoss{"deletes rows", t})
			}
		case sqlUpdate.MatchString(st):
			if t := norm(sqlUpdate.FindStringSubmatch(st)[1]); !created[t] {
				if sqlWhere.MatchString(st) {
					out = append(out, sqlLoss{"writes rows", t})
				} else {
					out = append(out, sqlLoss{"rewrites every row", t})
				}
			}
		case sqlInsert.MatchString(st):
			// A rebuild's copy into its new table is not a write; a row
			// written into a table that already holds data is (it could be
			// an approval no person gave).
			if t := norm(sqlInsert.FindStringSubmatch(st)[1]); !created[t] {
				out = append(out, sqlLoss{"writes rows", t})
			}
		case sqlTrigger.MatchString(st):
			out = append(out, sqlLoss{"adds a trigger, which writes on its own", norm(sqlTrigger.FindStringSubmatch(st)[1])})
		}
	}
	return out
}
