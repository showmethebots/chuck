package powers

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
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
// named as one to check. Silence means chuck knows every statement and every
// name in the file: anything else makes the file one it could not read.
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
	losses, unread := destructiveSQL(strings.Join(added, "\n"))
	if unread == "" && noLineEnd.MatchString(c.Patch) {
		// GitHub shows a link as a file that holds only where it points, and
		// a folder can be named to make that read as SQL.
		unread = "it does not end with a new line, so it may be a link to another file"
	}
	if unread != "" {
		s.add(Finding{Kind: KindUnread, What: c.Path, File: c.Path, Line: first, Note: "chuck cannot tell what this migration does: " + unread})
	}
	for _, d := range losses {
		s.add(Finding{Kind: KindDestructive, What: d.table, File: c.Path, Line: first, Note: d.what})
	}
}

type sqlLoss struct{ what, table string }

// ident is a table's or column's name in a statement as splitSQL gives it,
// where every quoted name or text is a placeholder.
const ident = `(` + word + `(?: ?\. ?` + word + `)?)`

const word = `(?:"[0-9]+"|[A-Za-z_\x{80}-\x{10FFFF}][0-9A-Za-z_$\x{80}-\x{10FFFF}]*)`

// parens is an expression in parentheses, with one more pair inside at most.
const parens = `\((?:[^()]|\([^()]*\))*\)`

var (
	// plainName is a name SQLite and chuck compare alike.
	plainName = regexp.MustCompile(`^[0-9A-Za-z_ -]+$`)
	noLineEnd = regexp.MustCompile(`(?m)^\+.*\n\\ No newline`)
	// sqlVerb is the statements whose name a note may show: the rest is a
	// builder's own words.
	sqlVerb = regexp.MustCompile(`(?i)^(?:ALTER TABLE|ANALYZE|ATTACH|CREATE|DETACH|DROP|EXPLAIN|GRANT|MERGE|PRAGMA|REINDEX|RELEASE|REVOKE|ROLLBACK|SAVEPOINT|SET|VACUUM|VALUES)\b`)
	// What loses and writes nothing.
	sqlHarmless  = regexp.MustCompile(`(?i)^(?:SELECT\b.*|CREATE (?:UNIQUE )?INDEX\b.*|PRAGMA defer_foreign_keys ?= ?(?:ON|OFF|TRUE|FALSE|[01]))$`)
	sqlBegin     = regexp.MustCompile(`(?i)^BEGIN(?: TRANSACTION)?$`)
	sqlCommit    = regexp.MustCompile(`(?i)^(?:COMMIT|END)(?: TRANSACTION)?$`)
	sqlForeign   = regexp.MustCompile(`(?i)^PRAGMA foreign_keys ?= ?(?:(ON|TRUE|1)|OFF|FALSE|0)$`)
	sqlDropOther = regexp.MustCompile(`(?i)^DROP (TRIGGER|INDEX|VIEW) (?:IF EXISTS )?` + ident + `$`)
	sqlView      = regexp.MustCompile(`(?i)^CREATE (?:TEMP(?:ORARY)? )?VIEW (?:IF NOT EXISTS )?` + ident)
	// A new column's default is what every old row then holds.
	sqlAddColumn = regexp.MustCompile(`(?i)^ALTER TABLE ` + ident + ` ADD\b`)
	// sqlPlainColumn is an ADD that makes a new column and does nothing else.
	sqlPlainColumn = regexp.MustCompile(`(?i)^ALTER TABLE ` + ident + ` ADD (?:COLUMN )?(` + word + `)` +
		`(?: (?:INTEGER|INT|BIGINT|SMALLINT|TINYINT|TEXT|REAL|BLOB|NUMERIC|DECIMAL|FLOAT|DOUBLE|BOOLEAN|DATE|DATETIME|TIME|TIMESTAMP|TIMESTAMPTZ|VARCHAR|CHAR|UUID|JSONB?|ANY)(?: ?\([0-9, ]+\))?)?` +
		`(?: ?(?:NOT NULL|NULL|DEFAULT ?(?:"[0-9]+"|[^ ,()]+)|COLLATE ` + word + `|CHECK ?` + parens +
		`|REFERENCES ` + word + ` ?(?:\([^()]*\))?(?: ?ON (?:DELETE|UPDATE) (?:CASCADE|RESTRICT|SET NULL|SET DEFAULT|NO ACTION))*))*$`)
	sqlCheck        = regexp.MustCompile(`(?i)\bCHECK ?` + parens)
	sqlWord         = regexp.MustCompile(word)
	sqlCheckWord    = regexp.MustCompile(`(?i)^(?:AND|BETWEEN|FALSE|GLOB|IN|IS|LENGTH|LIKE|NOT|NULL|OR|TRUE)$`)
	sqlDefault      = regexp.MustCompile(`(?i)\bDEFAULT ?("[0-9]+"|\(|[^ ,)]+)`)
	sqlWrites       = regexp.MustCompile(`(?i)\b(?:INSERT|REPLACE|UPDATE|DELETE)\b`)
	sqlSpace        = regexp.MustCompile(`\s+`)
	sqlCreate       = regexp.MustCompile(`(?i)^CREATE\s+(?:TEMP(?:ORARY)?\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?` + ident)
	sqlCreateAs     = regexp.MustCompile(`(?i)^CREATE\s+(?:TEMP(?:ORARY)?\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?` + ident + `\s+AS\b`)
	sqlTemp         = regexp.MustCompile(`(?i)^CREATE\s+TEMP`)
	sqlDropTable    = regexp.MustCompile(`(?i)^DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?` + ident)
	sqlAlterDrop    = regexp.MustCompile(`(?i)^ALTER\s+TABLE\s+` + ident + `\s+DROP\b`)
	sqlRenameTable  = regexp.MustCompile(`(?i)^ALTER\s+TABLE\s+` + ident + `\s+RENAME\s+TO\s+` + ident)
	sqlRenameColumn = regexp.MustCompile(`(?i)^ALTER\s+TABLE\s+` + ident + `\s+RENAME\s+(?:COLUMN\s+)?` + ident + `\s+TO\b`)
	sqlTruncate     = regexp.MustCompile(`(?i)^TRUNCATE\s+(?:TABLE\s+)?` + ident)
	sqlDelete       = regexp.MustCompile(`(?i)^DELETE\s+FROM\s+` + ident)
	sqlUpdate       = regexp.MustCompile(`(?i)^UPDATE\s+(?:OR\s+\w+\s+)?` + ident)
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

// quote is what a quoted name or text holds, and whether single quotes held
// it, which make it a text wherever one can stand.
type quote struct {
	text   string
	single bool
}

// splitSQL splits a migration into statements the way SQLite reads it: a
// semicolon or a comment mark inside quotes is text. Each quoted name or
// text becomes a placeholder, "0", "1" and so on, whose content is in
// quotes. unread says why the statements may not be all there is: a quote
// that never closes, or a character with no business in a migration, such as
// a variable's, which can hold a quote of its own.
func splitSQL(sql string) (stmts []string, quotes []quote, unread string) {
	sql = strings.TrimPrefix(sql, "\ufeff")
	var st strings.Builder
	end := func() {
		if t := strings.TrimSpace(sqlSpace.ReplaceAllString(st.String(), " ")); t != "" {
			stmts = append(stmts, t)
		}
		st.Reset()
	}
	for i := 0; i < len(sql); {
		c := sql[i]
		closer := c
		switch {
		case strings.HasPrefix(sql[i:], "--"):
			n := strings.IndexByte(sql[i:], '\n')
			if n < 0 {
				n = len(sql) - i
			}
			i += n
			st.WriteByte(' ')
			continue
		case strings.HasPrefix(sql[i:], "/*"):
			n := strings.Index(sql[i+2:], "*/")
			if n < 0 {
				end()
				return stmts, quotes, unread
			}
			i += n + 4
			st.WriteByte(' ')
			continue
		case c == ';':
			end()
			i++
			continue
		case c == '[':
			closer = ']'
		case c != '\'' && c != '"' && c != '`':
			if c >= 0x7f || c < ' ' && !strings.ContainsRune("\t\n\f\r", rune(c)) || strings.IndexByte(`$:@#?\`, c) >= 0 {
				unread = "it has a character outside quotes that SQL does not need"
			}
			st.WriteByte(c)
			i++
			continue
		}
		var q strings.Builder
		for i++; ; i++ {
			if i >= len(sql) {
				end()
				return stmts, quotes, "a quote in it never closes"
			}
			if sql[i] == closer {
				// Twice is one of it, except in brackets.
				if closer == ']' || i+1 >= len(sql) || sql[i+1] != closer {
					break
				}
				i++
			}
			q.WriteByte(sql[i])
		}
		i++
		fmt.Fprintf(&st, ` "%d" `, len(quotes))
		quotes = append(quotes, quote{q.String(), c == '\''})
	}
	end()
	return stmts, quotes, unread
}

// destructiveSQL lists what a migration's SQL loses or writes, judging
// each statement in order. unread says why there may be more, "" when there
// is not.
func destructiveSQL(sql string) (out []sqlLoss, unread string) {
	stmts, quotes, unread := splitSQL(sql)
	if len(stmts) == 0 && unread == "" {
		// A link's patch is only where it points.
		unread = "it holds no statement"
	}
	// norm is a name as SQLite compares it: no quotes, in lower case, with
	// its schema only when that is not main.
	norm := func(name string) string {
		parts := strings.Split(name, ".")
		for i, p := range parts {
			p = strings.TrimSpace(p)
			if n, err := strconv.Atoi(strings.Trim(p, `"`)); err == nil && n < len(quotes) {
				p = quotes[n].text
			}
			if !plainName.MatchString(p) {
				// Quoted again, so it is never taken for a schema and a name.
				unread, p = "it names a table in characters chuck does not compare", strconv.Quote(p)
			}
			parts[i] = strings.ToLower(p)
		}
		if len(parts) == 2 && parts[0] == "main" {
			return parts[1]
		}
		if len(parts) == 2 && parts[0] != "temp" {
			unread = "it uses a database other than main and temp"
		}
		return strings.Join(parts, ".")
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
	// temp are those gone when the connection closes, named temp.<name>:
	// a name alone means one of them first. filled are those made with
	// rows in them, by a query.
	temp, filled := map[string]bool{}, map[string]bool{}
	name := func(raw string) string {
		t := norm(raw)
		if !strings.Contains(raw, ".") && temp["temp."+t] {
			return "temp." + t
		}
		return t
	}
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
	// begun is whether the file is in a transaction of its own, and unkeyed
	// whether it has turned foreign keys off.
	begun, unkeyed, body := false, false, false // body: in a trigger's
	for _, st := range stmts {
		switch {
		case sqlCreate.MatchString(st):
			t := norm(sqlCreate.FindStringSubmatch(st)[1])
			if sqlTemp.MatchString(st) && !strings.HasPrefix(t, "temp.") {
				t = "temp." + t
			}
			// A temporary table takes its name from the real one, new or not.
			temp[t] = strings.HasPrefix(t, "temp.")
			if !sqlIfNotExists.MatchString(st) {
				created[t], filled[t] = true, sqlCreateAs.MatchString(st)
			}
		case sqlTrigger.MatchString(st):
			body = true
			out = append(out, sqlLoss{"adds a trigger, which writes on its own", name(sqlTrigger.FindStringSubmatch(st)[1])})
		case sqlDropTable.MatchString(st):
			t := name(sqlDropTable.FindStringSubmatch(st)[1])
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
			delete(temp, t)
			if r := into[t]; r != nil { // its copy goes with it
				if of[r.old] == r {
					delete(of, r.old)
				}
				delete(into, t)
			}
		case sqlRenameTable.MatchString(st):
			m := sqlRenameTable.FindStringSubmatch(st)
			from, to := name(m[1]), norm(m[2])
			if r := into[from]; r == nil || r.old != to {
				out = append(out, sqlLoss{"renames a table", from})
			}
			delete(created, from)
			delete(temp, from)
			delete(into, from)
		case sqlRenameColumn.MatchString(st):
			out = append(out, sqlLoss{"renames a column", name(sqlRenameColumn.FindStringSubmatch(st)[1])})
		case sqlAlterDrop.MatchString(st):
			out = append(out, sqlLoss{"drops a column or constraint", name(sqlAlterDrop.FindStringSubmatch(st)[1])})
		case sqlTruncate.MatchString(st):
			out = append(out, sqlLoss{"empties a table", name(sqlTruncate.FindStringSubmatch(st)[1])})
		case sqlCopyAll.MatchString(st) || sqlCopyList.MatchString(st):
			// A rebuild's own copy is not a write; any other copy is, a
			// second one into the same table too.
			m, whole := sqlCopyAll.FindStringSubmatch(st), true
			if m == nil {
				m, whole = sqlCopyList.FindStringSubmatch(st), false
			}
			switch to, from := name(m[1]), name(m[2]); {
			case created[to] && !temp[to] && !filled[to] && takes[to] == from && into[to] == nil:
				r := &rebuild{old: from, whole: whole}
				into[to], of[from] = r, r
			case !own(to):
				out = append(out, sqlLoss{"writes rows", to})
			}
		case sqlDelete.MatchString(st):
			if t := name(sqlDelete.FindStringSubmatch(st)[1]); !own(t) {
				out = append(out, sqlLoss{"deletes rows", t})
			}
		case sqlUpdate.MatchString(st):
			if t := name(sqlUpdate.FindStringSubmatch(st)[1]); !own(t) {
				if sqlWhere.MatchString(st) {
					out = append(out, sqlLoss{"writes rows", t})
				} else {
					out = append(out, sqlLoss{"rewrites every row", t})
				}
			}
		case sqlInsert.MatchString(st):
			// A row written into a table that already holds data could be
			// an approval no person gave.
			if t := name(sqlInsert.FindStringSubmatch(st)[1]); !own(t) {
				out = append(out, sqlLoss{"writes rows", t})
			}
		case sqlDropOther.MatchString(st):
			// A trigger can guard a table, and a unique index keeps rows out.
			m := sqlDropOther.FindStringSubmatch(st)
			out = append(out, sqlLoss{map[string]string{"t": "drops a trigger", "i": "drops an index", "v": "drops a view"}[strings.ToLower(m[1][:1])], norm(m[2])})
		case sqlView.MatchString(st):
			out = append(out, sqlLoss{"adds a view, which can stand in for a table", norm(sqlView.FindStringSubmatch(st)[1])})
		case sqlAddColumn.MatchString(st):
			t := name(sqlAddColumn.FindStringSubmatch(st)[1])
			switch {
			case fills(st, quotes):
				out = append(out, sqlLoss{"adds a column that gives every row a value", t})
			case !plainColumn(st, quotes):
				out = append(out, sqlLoss{"adds to a table something other than a plain new column", t})
			}
		case sqlBegin.MatchString(st):
			begun = true
		case sqlCommit.MatchString(st):
			if body {
				body = false
				break
			}
			if !begun {
				unread = "it ends a transaction it did not begin"
			}
			begun = false
		case sqlForeign.MatchString(st):
			// Turning them on again does nothing inside a transaction.
			if on := sqlForeign.FindStringSubmatch(st)[1] != ""; !on || !begun {
				unkeyed = !on
			}
		case sqlWith.MatchString(st):
			writes := sqlWithWrite.FindAllStringSubmatch(st, -1)
			if len(writes) != len(sqlWrites.FindAllString(st, -1)) {
				unread = "it writes in a way chuck does not know"
			}
			for _, m := range writes {
				t := name(m[1] + m[2] + m[3])
				if !own(t) {
					out = append(out, sqlLoss{"writes rows", t})
				}
			}
		case !sqlHarmless.MatchString(st):
			unread = "it has a statement chuck does not know"
			if v := sqlVerb.FindString(st); v != "" {
				unread += " (" + strings.ToUpper(v) + ")"
			}
		}
	}
	for _, t := range slices.Sorted(maps.Keys(temp)) {
		if temp[t] {
			out = append(out, sqlLoss{"leaves a temporary table, which can stand in for a real one", t})
		}
	}
	if unkeyed {
		out = append(out, sqlLoss{"turns off foreign keys and leaves them off", "foreign_keys"})
	}
	return out, unread
}

// quoteOf is the quote a word of a statement stands for, if it is one.
func quoteOf(w string, quotes []quote) (quote, bool) {
	n, err := strconv.Atoi(strings.Trim(w, `"`))
	if !strings.HasPrefix(w, `"`) || err != nil || n >= len(quotes) {
		return quote{text: w}, false
	}
	return quotes[n], true
}

// fills reports whether a new column's default says anything: nothing, zero
// and an empty text do not. In quotes, null and false are text.
func fills(st string, quotes []quote) bool {
	for _, m := range sqlDefault.FindAllStringSubmatch(st, -1) {
		q, quoted := quoteOf(m[1], quotes)
		if quoted && q.text == "" {
			continue
		}
		if v := strings.ToLower(q.text); quoted || v != "0" && v != "null" && v != "false" {
			return true
		}
	}
	return false
}

// plainColumn reports whether an ADD makes a new column and nothing else: a
// generated one gives old rows a value, and a check that reads another
// column changes what the table takes.
func plainColumn(st string, quotes []quote) bool {
	m := sqlPlainColumn.FindStringSubmatch(st)
	if m == nil {
		return false
	}
	column, _ := quoteOf(m[2], quotes)
	for _, c := range sqlCheck.FindAllString(st, -1) {
		for _, w := range sqlWord.FindAllString(c[len("CHECK"):], -1) {
			q, quoted := quoteOf(w, quotes)
			if !q.single && !strings.EqualFold(q.text, column.text) && (quoted || !sqlCheckWord.MatchString(w)) {
				return false
			}
		}
	}
	return true
}
