package laravel

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"skiff/internal/executor"
	"skiff/internal/shell"
)

// The database browser runs queries with each engine's own command-line
// client, as the database's own user (never root), and parses their output:
//
//   - MySQL: mysql --xml, which marks NULL unambiguously;
//   - PostgreSQL: psql's unaligned output with control characters between
//     fields and rows, NULL as a marker, and a footer after each result;
//   - SQLite: sqlite3, as the site's user, read-only unless asked otherwise.
//
// Every query has a time limit, and output beyond MaxResultBytes is cut off.

// DBTarget is a database to browse.
type DBTarget struct {
	Kind     string // "mysql", "postgres" or "sqlite"
	Name     string // MySQL/PostgreSQL database
	User     string
	Password string
	Domain   string // SQLite: the site
	Rel      string // SQLite: path inside shared/
}

// ResultSet is what one statement returned.
type ResultSet struct {
	Columns   []string
	Rows      [][]*string // nil = NULL
	Truncated bool        // more rows than shown
}

// QueryResult is everything a run of SQL returned.
type QueryResult struct {
	Sets      []ResultSet
	Error     string
	Truncated bool // the output was cut off
	Took      time.Duration
}

const (
	MaxResultBytes = 16 << 20
	MaxResultRows  = 1000
	queryTimeout   = 30 // seconds
	nullMark       = "\x01N\x01"
	fieldSep       = "\x1f"
	recordSep      = "\x1e"
)

var identRe = regexp.MustCompile(`^[A-Za-z0-9_$][A-Za-z0-9_$ .-]{0,63}$`)

// ValidIdent accepts table and column names the browser will quote.
func ValidIdent(s string) bool { return identRe.MatchString(s) && !strings.Contains(s, "..") }

// QuoteIdent quotes a table or column name for the engine.
func QuoteIdent(kind, s string) string {
	if kind == "mysql" {
		return "`" + strings.ReplaceAll(s, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// QuoteString quotes a text value for the engine.
func QuoteString(kind, s string) string {
	s = strings.ReplaceAll(s, "'", "''")
	if kind == "mysql" {
		s = strings.ReplaceAll(s, `\`, `\\`)
	}
	return "'" + s + "'"
}

// BrowseSQL selects a page of a table's rows: sorted by a column, filtered
// to rows whose column contains some text.
func BrowseSQL(kind, table, sortCol string, desc bool, filterCol, filter string, limit, offset int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "SELECT * FROM %s", QuoteIdent(kind, table))
	if filterCol != "" && filter != "" {
		cast := "CAST(%s AS CHAR)"
		if kind == "postgres" {
			cast = "CAST(%s AS TEXT)"
		} else if kind == "sqlite" {
			cast = "CAST(%s AS TEXT)"
		}
		like := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(filter) + "%"
		op := "LIKE"
		if kind == "postgres" {
			op = "ILIKE"
		}
		fmt.Fprintf(&b, " WHERE "+cast+" %s %s ESCAPE '\\'", QuoteIdent(kind, filterCol), op, QuoteString(kind, like))
		if kind == "mysql" {
			// MySQL's string literals treat backslashes as escapes; the
			// ESCAPE clause needs one actual backslash.
			s := b.String()
			b.Reset()
			b.WriteString(strings.Replace(s, "ESCAPE '\\'", "ESCAPE '\\\\'", 1))
		}
	}
	if sortCol != "" {
		dir := "ASC"
		if desc {
			dir = "DESC"
		}
		fmt.Fprintf(&b, " ORDER BY %s %s", QuoteIdent(kind, sortCol), dir)
	}
	fmt.Fprintf(&b, " LIMIT %d OFFSET %d", limit, offset)
	return b.String()
}

func (t DBTarget) check() error {
	switch t.Kind {
	case "mysql", "postgres":
		if t.Name == "" || t.User == "" || !ValidIdent(t.Name) || !ValidIdent(t.User) {
			return fmt.Errorf("unknown database")
		}
	case "sqlite":
		if _, ok := SQLitePath(t.Domain, t.Rel); !ok || checkDomainPath(t.Domain) != nil {
			return fmt.Errorf("unknown SQLite database")
		}
	default:
		return fmt.Errorf("unknown database engine %q", t.Kind)
	}
	return nil
}

// Query runs SQL against the database. readOnly runs it in a read-only
// transaction (a read-only connection for SQLite), so it can't change data.
func (d *Deployer) Query(ctx context.Context, t DBTarget, sql string, readOnly bool) (QueryResult, error) {
	if err := t.check(); err != nil {
		return QueryResult{}, err
	}
	// One terminating semicolon, added here: an empty statement is an error
	// to the mysql client.
	sql = strings.TrimRight(strings.TrimSpace(sql), "; \t\r\n")
	if sql == "" {
		return QueryResult{}, errors.New("enter a query")
	}
	var script, input string
	opt := executor.Options{}
	switch t.Kind {
	case "mysql":
		input = fmt.Sprintf("SET SESSION MAX_EXECUTION_TIME=%d;\n", queryTimeout*1000)
		if readOnly {
			input += "SET SESSION TRANSACTION READ ONLY;\nSTART TRANSACTION READ ONLY;\n" + sql + ";\nROLLBACK;\n"
		} else {
			input += sql + ";\n"
		}
		script = `CNF="$(mktemp)"; trap 'rm -f "$CNF" "$ERR"' EXIT
chmod 600 "$CNF"
printf '[client]\nuser=%s\npassword=%s\n' "$SKIFF_DB_USER" "$SKIFF_DB_PASSWORD" > "$CNF"
client() { timeout 40 mysql --defaults-file="$CNF" --protocol=TCP --host=127.0.0.1 --xml --default-character-set=utf8mb4 --database="$SKIFF_DB_NAME"; }`
		opt.Env = []string{"SKIFF_DB_USER=" + t.User, "SKIFF_DB_PASSWORD=" + t.Password, "SKIFF_DB_NAME=" + t.Name}
	case "postgres":
		input = fmt.Sprintf("SET statement_timeout = '%ds';\n", queryTimeout)
		if readOnly {
			input += "BEGIN READ ONLY;\n" + sql + ";\nROLLBACK;\n"
		} else {
			input += sql + ";\n"
		}
		script = `trap 'rm -f "$ERR"' EXIT
client() { PGPASSWORD="$SKIFF_DB_PASSWORD" PGCONNECT_TIMEOUT=10 timeout 40 psql -X -q -h 127.0.0.1 -U "$SKIFF_DB_USER" -d "$SKIFF_DB_NAME" -v ON_ERROR_STOP=1 -A -F "$(printf '\037')" -R "$(printf '\036')" -P "null=$(printf '\001N\001')" -P footer=on -f -; }`
		opt.Env = []string{"SKIFF_DB_USER=" + t.User, "SKIFF_DB_PASSWORD=" + t.Password, "SKIFF_DB_NAME=" + t.Name}
	case "sqlite":
		path, _ := SQLitePath(t.Domain, t.Rel)
		ro := ""
		if readOnly {
			ro = "-readonly "
		}
		input = sql + ";\n"
		// As the site's user, who owns the file (root would follow a link the
		// site planted), and only the last statement's rows (sqlite3 prints
		// results back to back).
		script = fmt.Sprintf(`trap 'rm -f "$ERR"' EXIT
command -v sqlite3 >/dev/null 2>&1 || { echo "The sqlite3 command isn't installed; Skiff installs it the first time you open a SQLite database." >&2; exit 1; }
client() { timeout 40 runuser -u %s -- sqlite3 %s-batch -bail -header -separator "$(printf '\037')" -newline "$(printf '\036')" -nullvalue "$(printf '\001N\001')" -cmd '.timeout 5000' %s; }`, SiteUser, ro, shell.Quote(path))
	}
	script += fmt.Sprintf(`
ERR="$(mktemp)"
set +e
client 2>"$ERR" | head -c %d
rc=${PIPESTATUS[0]}
set -e
printf '\035SKIFF_ERR\035'
head -c 4000 "$ERR"
printf '\035SKIFF_RC=%%s' "$rc"`, MaxResultBytes)
	opt.Stdin = strings.NewReader(input)
	var out bytes.Buffer
	start := time.Now()
	if err := d.Exec.Run(ctx, script, opt, &out); err != nil {
		return QueryResult{}, err
	}
	res := QueryResult{Took: time.Since(start)}
	body, rest, ok := strings.Cut(out.String(), "\x1dSKIFF_ERR\x1d")
	if !ok {
		return res, errors.New("unexpected output from the database client")
	}
	errText, rcText, _ := strings.Cut(rest, "\x1dSKIFF_RC=")
	rc, _ := strconv.Atoi(strings.TrimSpace(rcText))
	res.Truncated = len(body) >= MaxResultBytes || rc == 141
	var perr error
	switch t.Kind {
	case "mysql":
		res.Sets, perr = parseMySQLXML(body)
	case "postgres":
		res.Sets = parseUnaligned(body, true)
	case "sqlite":
		res.Sets = parseUnaligned(body, false)
	}
	if perr != nil && rc == 0 {
		return res, perr
	}
	switch {
	case rc == 124:
		res.Error = fmt.Sprintf("The query took longer than %d seconds and was stopped.", queryTimeout)
	case rc != 0 && rc != 141:
		res.Error = cleanDBError(errText)
		if res.Error == "" {
			res.Error = fmt.Sprintf("The database client exited with status %d.", rc)
		}
	}
	for i := range res.Sets {
		if len(res.Sets[i].Rows) > MaxResultRows {
			res.Sets[i].Rows = res.Sets[i].Rows[:MaxResultRows]
			res.Sets[i].Truncated = true
		}
	}
	return res, nil
}

var (
	mysqlLineRe = regexp.MustCompile(` at line \d+:`)
	psqlLineRe  = regexp.MustCompile(`^psql:<stdin>:\d+: `)
)

// cleanDBError drops line numbers, which count the lines Skiff adds before
// your query.
func cleanDBError(s string) string {
	var keep []string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		line = strings.TrimSpace(line)
		line = mysqlLineRe.ReplaceAllString(line, ":")
		line = psqlLineRe.ReplaceAllString(line, "")
		if line == "" || strings.Contains(line, "Using a password on the command line") {
			continue
		}
		keep = append(keep, line)
	}
	return strings.Join(keep, "\n")
}

// parseMySQLXML reads mysql --xml output: <resultset> per statement with
// rows, <field name=… xsi:nil="true"/> for NULL.
func parseMySQLXML(s string) ([]ResultSet, error) {
	var sets []ResultSet
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	dec := xml.NewDecoder(strings.NewReader(s))
	dec.Strict = false
	var cur *ResultSet
	var row []*string
	var cols []string
	inRow, inField, isNull := false, false, false
	var text strings.Builder
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if cur != nil { // cut off mid-way: keep what's complete
				sets = append(sets, *cur)
			}
			return sets, nil
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "resultset":
				cur = &ResultSet{}
				cols = nil
			case "row":
				inRow, row = true, nil
			case "field":
				if inRow {
					inField, isNull = true, false
					text.Reset()
					for _, a := range el.Attr {
						if a.Name.Local == "name" && len(cur.Rows) == 0 {
							cols = append(cols, a.Value)
						}
						if a.Name.Local == "nil" && a.Value == "true" {
							isNull = true
						}
					}
				}
			}
		case xml.CharData:
			if inField {
				text.Write(el)
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "field":
				if inField {
					if isNull {
						row = append(row, nil)
					} else {
						v := text.String()
						row = append(row, &v)
					}
					inField = false
				}
			case "row":
				if cur != nil {
					if len(cur.Rows) == 0 {
						cur.Columns = cols
					}
					cur.Rows = append(cur.Rows, row)
				}
				inRow = false
			case "resultset":
				if cur != nil {
					sets = append(sets, *cur)
					cur = nil
				}
			}
		}
	}
	return sets, nil
}

var footerLineRe = regexp.MustCompile(`^\(\d+ rows?\)(\n|$)`)

// parseUnaligned reads psql's or sqlite3's output: records split by \x1e,
// fields by \x1f, the first record of each result its header. psql ends each
// result with a "(N rows)" footer; sqlite3 has none, so its output is one
// result (the browser runs one statement at a time there).
func parseUnaligned(s string, footers bool) []ResultSet {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return nil
	}
	var sets []ResultSet
	var cur *ResultSet
	recs := strings.Split(s, recordSep)
	if n := len(recs); n > 0 && strings.TrimSpace(recs[n-1]) == "" {
		recs = recs[:n-1] // after the last separator
	}
	for _, rec := range recs {
		rec = strings.TrimPrefix(rec, "\n")
		// psql ends a result with "(N rows)" and a newline, and the next
		// result's header follows straight after it.
		if footers {
			if m := footerLineRe.FindStringIndex(rec); m != nil {
				if cur != nil {
					sets = append(sets, *cur)
				}
				cur = nil
				rec = rec[m[1]:]
				if strings.TrimSpace(rec) == "" {
					continue
				}
			}
		}
		if cur == nil {
			if strings.TrimSpace(rec) == "" {
				continue
			}
			cur = &ResultSet{Columns: strings.Split(rec, fieldSep)}
			continue
		}
		fields := strings.Split(rec, fieldSep)
		row := make([]*string, len(fields))
		for i, f := range fields {
			if f != nullMark {
				v := f
				row[i] = &v
			}
		}
		cur.Rows = append(cur.Rows, row)
	}
	if cur != nil {
		sets = append(sets, *cur)
	}
	return sets
}

// TablesSQL lists tables and views with estimated rows and size.
func TablesSQL(kind string) string {
	switch kind {
	case "mysql":
		return "SELECT TABLE_NAME AS name, TABLE_TYPE AS type, TABLE_ROWS AS est_rows, DATA_LENGTH + INDEX_LENGTH AS bytes FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() ORDER BY TABLE_NAME"
	case "postgres":
		return "SELECT c.relname AS name, CASE c.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'VIEW' ELSE 'BASE TABLE' END AS type, GREATEST(c.reltuples, 0)::bigint AS est_rows, pg_total_relation_size(c.oid) AS bytes FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relkind IN ('r', 'v', 'm', 'p') ORDER BY c.relname"
	}
	return "SELECT name, CASE type WHEN 'view' THEN 'VIEW' ELSE 'BASE TABLE' END AS type, NULL AS est_rows, NULL AS bytes FROM sqlite_master WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite_%' ORDER BY name"
}

// ColumnsSQL describes a table's columns: name, type, nullable, default, key.
func ColumnsSQL(kind, table string) string {
	switch kind {
	case "mysql":
		return "SELECT COLUMN_NAME AS name, COLUMN_TYPE AS type, IS_NULLABLE AS nullable, COLUMN_DEFAULT AS `default`, COLUMN_KEY AS `key`, EXTRA AS extra FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = " + QuoteString(kind, table) + " ORDER BY ORDINAL_POSITION"
	case "postgres":
		return "SELECT c.column_name AS name, c.data_type AS type, c.is_nullable AS nullable, c.column_default AS default, CASE WHEN k.column_name IS NOT NULL THEN 'PRI' ELSE '' END AS key, '' AS extra FROM information_schema.columns c LEFT JOIN (SELECT kcu.column_name FROM information_schema.table_constraints tc JOIN information_schema.key_column_usage kcu ON kcu.constraint_name = tc.constraint_name AND kcu.table_schema = tc.table_schema WHERE tc.constraint_type = 'PRIMARY KEY' AND tc.table_schema = 'public' AND tc.table_name = " + QuoteString(kind, table) + ") k ON k.column_name = c.column_name WHERE c.table_schema = 'public' AND c.table_name = " + QuoteString(kind, table) + " ORDER BY c.ordinal_position"
	}
	return "SELECT name, type, CASE \"notnull\" WHEN 1 THEN 'NO' ELSE 'YES' END AS nullable, dflt_value AS \"default\", CASE WHEN pk > 0 THEN 'PRI' ELSE '' END AS key, '' AS extra FROM pragma_table_info(" + QuoteString(kind, table) + ")"
}

// IndexesSQL lists a table's indexes.
func IndexesSQL(kind, table string) string {
	switch kind {
	case "mysql":
		return "SELECT INDEX_NAME AS name, GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX SEPARATOR ', ') AS columns, CASE WHEN MIN(NON_UNIQUE) = 0 THEN 'yes' ELSE 'no' END AS `unique` FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = " + QuoteString(kind, table) + " GROUP BY INDEX_NAME ORDER BY INDEX_NAME = 'PRIMARY' DESC, INDEX_NAME"
	case "postgres":
		return "SELECT indexname AS name, indexdef AS definition FROM pg_indexes WHERE schemaname = 'public' AND tablename = " + QuoteString(kind, table) + " ORDER BY indexname"
	}
	return "SELECT name, sql AS definition FROM sqlite_master WHERE type = 'index' AND tbl_name = " + QuoteString(kind, table) + " ORDER BY name"
}

// CountSQL counts a table's rows, optionally filtered as in BrowseSQL.
func CountSQL(kind, table, filterCol, filter string) string {
	q := BrowseSQL(kind, table, "", false, filterCol, filter, 1, 0)
	q = strings.Replace(q, "SELECT * FROM", "SELECT COUNT(*) AS n FROM", 1)
	return strings.TrimSuffix(q, " LIMIT 1 OFFSET 0")
}

// EnsureSQLiteCLI installs the sqlite3 command if it's missing.
func (d *Deployer) EnsureSQLiteCLI(ctx context.Context, w io.Writer) error {
	return d.run(ctx, w, pkgsInstalledFn+`if ! command -v sqlite3 >/dev/null 2>&1; then
    export DEBIAN_FRONTEND=noninteractive
    apt_update
    apt_install sqlite3
fi
sqlite3 --version | cut -d' ' -f1`, executor.Options{})
}
