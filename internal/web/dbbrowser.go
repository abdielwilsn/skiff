package web

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"skiff/internal/laravel"
	"skiff/internal/store"
)

// The database browser: a database's tables, their rows (sorted, filtered,
// page by page), their structure, and a SQL box that is read-only unless
// you allow changes. Queries run as the database's own user (see
// laravel/dbbrowse.go).

const browsePage = 50

type browseTable struct {
	Name, Type string
	Rows       string // estimate, as text ("" = unknown)
	Bytes      int64
}

type browserData struct {
	Sources []backupSource
	Src     backupSource
	Tables  []browseTable
	Table   string
	View    string // "rows", "structure", "sql"

	// Rows view
	Columns    []string
	Rows       [][]*string
	Page       int
	Pages      int
	Total      int64
	TotalAbout bool
	Sort, Dir  string
	Col, Q     string

	// Structure view
	Structure *laravel.ResultSet
	Indexes   *laravel.ResultSet

	// SQL view
	SQL    string
	Write  bool
	Result *laravel.QueryResult

	Error string
}

func (d browserData) Link(params ...string) string {
	v := url.Values{"src": {d.Src.ID}}
	if d.Table != "" {
		v.Set("table", d.Table)
	}
	for i := 0; i+1 < len(params); i += 2 {
		if params[i+1] == "" {
			v.Del(params[i])
		} else {
			v.Set(params[i], params[i+1])
		}
	}
	return "/databases/browse?" + v.Encode()
}

// PageLink keeps the current sorting and filter.
func (d browserData) PageLink(page int) string {
	return d.Link("view", "rows", "page", strconv.Itoa(page), "sort", d.Sort, "dir", d.Dir, "col", d.Col, "q", d.Q)
}

// SortLink sorts by a column, flipping the direction when it's sorted already.
func (d browserData) SortLink(col string) string {
	dir := "asc"
	if d.Sort == col && d.Dir == "asc" {
		dir = "desc"
	}
	return d.Link("view", "rows", "sort", col, "dir", dir, "col", d.Col, "q", d.Q)
}

func targetOf(src backupSource) laravel.DBTarget {
	return laravel.DBTarget{Kind: src.Kind, Name: src.DB, User: src.User, Password: src.Password, Domain: src.Domain, Rel: src.Rel}
}

// query runs SQL read-only with a time limit.
func (s *Server) query(ctx context.Context, src backupSource, sql string) (laravel.QueryResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	return s.deployer.Query(ctx, targetOf(src), sql, true)
}

func firstSet(r laravel.QueryResult) *laravel.ResultSet {
	if len(r.Sets) == 0 {
		return &laravel.ResultSet{}
	}
	return &r.Sets[len(r.Sets)-1]
}

func cell(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func (s *Server) browserPage(w http.ResponseWriter, r *http.Request, sess store.Session) {
	q := r.URL.Query()
	d := browserData{View: q.Get("view"), Table: q.Get("table"), Sort: q.Get("sort"), Dir: q.Get("dir"), Col: q.Get("col"), Q: q.Get("q")}
	d.Page, _ = strconv.Atoi(q.Get("page"))
	if r.Method == http.MethodPost {
		d.View, d.Table, d.SQL = "sql", r.FormValue("table"), r.FormValue("sql")
	}
	s.renderBrowser(w, r, sess, r.FormValue("src"), d)
}

func (s *Server) renderBrowser(w http.ResponseWriter, r *http.Request, sess store.Session, srcID string, d browserData) {
	ctx := r.Context()
	if s.cfg.DryRun {
		d.Error = "The database browser reads real databases, so it doesn't work in dry-run mode."
		s.render(w, r, "db_browser", http.StatusOK, pageFor(sess, "Database browser", "databases", d))
		return
	}
	lctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	d.Sources, _ = s.backupSources(lctx, nil)
	cancel()
	if srcID == "" && len(d.Sources) > 0 {
		srcID = d.Sources[0].ID
	}
	src, err := s.sourceOf(srcID)
	if err != nil {
		d.Error = "Pick a database: " + err.Error()
		s.render(w, r, "db_browser", http.StatusOK, pageFor(sess, "Database browser", "databases", d))
		return
	}
	d.Src = src
	if src.Kind == "sqlite" {
		ictx, icancel := context.WithTimeout(ctx, 3*time.Minute)
		if err := s.deployer.EnsureSQLiteCLI(ictx, io.Discard); err != nil {
			d.Error = "Couldn't install the sqlite3 command: " + err.Error()
		}
		icancel()
	}

	// Tables.
	res, err := s.query(ctx, src, laravel.TablesSQL(src.Kind))
	switch {
	case err != nil:
		d.Error = err.Error()
	case res.Error != "":
		d.Error = res.Error
	default:
		for _, row := range firstSet(res).Rows {
			if len(row) < 4 {
				continue
			}
			t := browseTable{Name: cell(row[0]), Type: cell(row[1]), Rows: cell(row[2])}
			t.Bytes, _ = strconv.ParseInt(cell(row[3]), 10, 64)
			d.Tables = append(d.Tables, t)
		}
	}
	if d.Table != "" && !slices.ContainsFunc(d.Tables, func(t browseTable) bool { return t.Name == d.Table }) {
		d.Table = ""
	}
	if d.Table == "" && len(d.Tables) > 0 && d.View != "sql" {
		d.Table = d.Tables[0].Name
	}
	if d.View == "" {
		d.View = "rows"
	}

	switch d.View {
	case "structure":
		if d.Table != "" {
			if res, err := s.query(ctx, src, laravel.ColumnsSQL(src.Kind, d.Table)); err == nil && res.Error == "" {
				d.Structure = firstSet(res)
			}
			if res, err := s.query(ctx, src, laravel.IndexesSQL(src.Kind, d.Table)); err == nil && res.Error == "" {
				d.Indexes = firstSet(res)
			}
		}
	case "sql":
		if d.SQL == "" && d.Table != "" {
			d.SQL = "SELECT * FROM " + laravel.QuoteIdent(src.Kind, d.Table) + " LIMIT 50"
		}
		if r.Method == http.MethodPost {
			d.Write = r.FormValue("write") == "1"
			if d.Write && r.FormValue("confirm") != "1" {
				d.Error = "Tick the box to confirm you want to change data."
				break
			}
			if d.Write {
				slog.Warn("database browser: SQL with changes allowed", "db", src.ID, "user", sess.Username)
			}
			qctx, qcancel := context.WithTimeout(ctx, 45*time.Second)
			result, err := s.deployer.Query(qctx, targetOf(src), d.SQL, !d.Write)
			qcancel()
			if err != nil {
				d.Error = err.Error()
			} else {
				d.Result = &result
			}
		}
	default:
		d.View = "rows"
		if d.Table != "" {
			s.loadRows(ctx, src, &d)
		}
	}
	s.render(w, r, "db_browser", http.StatusOK, pageFor(sess, src.Label+" · Database browser", "databases", d))
}

// loadRows fills a page of the table's rows.
func (s *Server) loadRows(ctx context.Context, src backupSource, d *browserData) {
	cols, err := s.query(ctx, src, laravel.ColumnsSQL(src.Kind, d.Table))
	if err != nil || cols.Error != "" {
		d.Error = "Couldn't read the table's columns."
		return
	}
	for _, row := range firstSet(cols).Rows {
		d.Columns = append(d.Columns, cell(row[0]))
	}
	if !slices.Contains(d.Columns, d.Sort) {
		d.Sort = ""
	}
	if d.Dir != "desc" {
		d.Dir = "asc"
	}
	if !slices.Contains(d.Columns, d.Col) {
		d.Col, d.Q = "", ""
	}
	if d.Page < 1 {
		d.Page = 1
	}
	// Exact counts are cheap except on very large tables.
	var est int64
	for _, t := range d.Tables {
		if t.Name == d.Table {
			est, _ = strconv.ParseInt(t.Rows, 10, 64)
		}
	}
	if est > 500000 && d.Q == "" {
		d.Total, d.TotalAbout = est, true
	} else if res, err := s.query(ctx, src, laravel.CountSQL(src.Kind, d.Table, d.Col, d.Q)); err == nil && res.Error == "" {
		if rows := firstSet(res).Rows; len(rows) > 0 && len(rows[0]) > 0 {
			d.Total, _ = strconv.ParseInt(cell(rows[0][0]), 10, 64)
		}
	}
	d.Pages = int((d.Total + browsePage - 1) / browsePage)
	if d.Pages < 1 {
		d.Pages = 1
	}
	if d.Page > d.Pages && !d.TotalAbout {
		d.Page = d.Pages
	}
	res, err := s.query(ctx, src, laravel.BrowseSQL(src.Kind, d.Table, d.Sort, d.Dir == "desc", d.Col, d.Q, browsePage, (d.Page-1)*browsePage))
	switch {
	case err != nil:
		d.Error = err.Error()
	case res.Error != "":
		d.Error = res.Error
	default:
		set := firstSet(res)
		if len(set.Columns) > 0 {
			d.Columns = set.Columns
		}
		d.Rows = set.Rows
	}
}

// exportTable downloads a table as CSV (up to MaxResultRows rows per
// request would be too few; the export reads up to 100,000).
func (s *Server) exportTable(w http.ResponseWriter, r *http.Request, _ store.Session) {
	src, err := s.sourceOf(r.URL.Query().Get("src"))
	table := r.URL.Query().Get("table")
	if err != nil || !laravel.ValidIdent(table) || s.cfg.DryRun {
		http.Error(w, "unknown database or table", http.StatusNotFound)
		return
	}
	const max = 100000
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	cw := csv.NewWriter(w)
	header := false
	for off := 0; off < max; off += laravel.MaxResultRows {
		res, err := s.deployer.Query(ctx, targetOf(src), laravel.BrowseSQL(src.Kind, table, "", false, "", "", laravel.MaxResultRows, off), true)
		if err != nil || res.Error != "" {
			if !header {
				msg := res.Error
				if err != nil {
					msg = err.Error()
				}
				http.Error(w, "Couldn't export: "+msg, http.StatusInternalServerError)
				return
			}
			break
		}
		set := firstSet(res)
		if !header {
			name := strings.NewReplacer("/", "_", ":", "_").Replace(src.Label + "-" + table)
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.csv"`, name))
			_ = cw.Write(set.Columns)
			header = true
		}
		for _, row := range set.Rows {
			rec := make([]string, len(row))
			for i, v := range row {
				rec[i] = cell(v)
			}
			_ = cw.Write(rec)
		}
		cw.Flush()
		if len(set.Rows) < laravel.MaxResultRows {
			break
		}
	}
	cw.Flush()
}
