package laravel

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func vals(row []*string) []string {
	out := make([]string, len(row))
	for i, v := range row {
		if v == nil {
			out[i] = "<NULL>"
		} else {
			out[i] = *v
		}
	}
	return out
}

func TestParseMySQLXML(t *testing.T) {
	out := `<?xml version="1.0"?>

<resultset statement="SELECT id, name, note FROM t
" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <row>
	<field name="id">1</field>
	<field name="name">O&apos;Brien &amp; &lt;co&gt;</field>
	<field name="note" xsi:nil="true" />
  </row>
  <row>
	<field name="id">2</field>
	<field name="name">NULL</field>
	<field name="note">line one
line two</field>
  </row>
</resultset>
<resultset statement="SELECT 1 AS one"><row><field name="one">1</field></row></resultset>
`
	sets, err := parseMySQLXML(out)
	if err != nil || len(sets) != 2 {
		t.Fatalf("sets = %d, %v", len(sets), err)
	}
	a := sets[0]
	if strings.Join(a.Columns, ",") != "id,name,note" || len(a.Rows) != 2 {
		t.Fatalf("first = %+v", a)
	}
	if got := strings.Join(vals(a.Rows[0]), "|"); got != "1|O'Brien & <co>|<NULL>" {
		t.Errorf("row 1 = %q", got)
	}
	if got := strings.Join(vals(a.Rows[1]), "|"); got != "2|NULL|line one\nline two" {
		t.Errorf("row 2 = %q (the text NULL must not become a NULL)", got)
	}
	// Cut off half-way: the complete rows are kept.
	cut, _ := parseMySQLXML(out[:strings.Index(out, "<field name=\"id\">2")])
	if len(cut) != 1 || len(cut[0].Rows) != 1 {
		t.Errorf("cut off output: %+v", cut)
	}
}

func TestParseUnaligned(t *testing.T) {
	// As psql prints it: the footer, a newline, then the next result's header.
	psql := "id\x1fname\x1e1\x1fAda\x1e2\x1f\x01N\x01\x1e(2 rows)\nn\x1e5\x1e(1 row)\n"
	sets := parseUnaligned(psql, true)
	if len(sets) != 2 || strings.Join(sets[0].Columns, ",") != "id,name" || len(sets[0].Rows) != 2 || sets[1].Columns[0] != "n" {
		t.Fatalf("psql sets = %+v", sets)
	}
	if got := strings.Join(vals(sets[0].Rows[1]), "|"); got != "2|<NULL>" {
		t.Errorf("NULL = %q", got)
	}
	if sets := parseUnaligned("id\x1fname\x1e(0 rows)\n", true); len(sets) != 1 || len(sets[0].Rows) != 0 {
		t.Errorf("empty result = %+v", sets)
	}
	lite := "name\x1ftype\x1eusers\x1fBASE TABLE\x1e"
	if sets := parseUnaligned(lite, false); len(sets) != 1 || len(sets[0].Rows) != 1 || *sets[0].Rows[0][0] != "users" {
		t.Errorf("sqlite = %+v", sets)
	}
}

func TestCleanDBError(t *testing.T) {
	for in, want := range map[string]string{
		"ERROR 1064 (42000) at line 4: You have an error": "ERROR 1064 (42000): You have an error",
		"psql:<stdin>:3: ERROR:  syntax error":            "ERROR:  syntax error",
		"mysql: [Warning] Using a password on the command line interface can be insecure.\nERROR 1146 (42S02) at line 2: Table missing": "ERROR 1146 (42S02): Table missing",
	} {
		if got := cleanDBError(in); got != want {
			t.Errorf("cleanDBError(%q) = %q", in, got)
		}
	}
}

func TestBrowseSQLQuoting(t *testing.T) {
	got := BrowseSQL("mysql", "users", "created_at", true, "email", "o'b%_\\", 50, 100)
	want := "SELECT * FROM `users` WHERE CAST(`email` AS CHAR) LIKE '%o''b\\\\%\\\\_\\\\\\\\%' ESCAPE '\\\\' ORDER BY `created_at` DESC LIMIT 50 OFFSET 100"
	if got != want {
		t.Errorf("mysql:\n got %s\nwant %s", got, want)
	}
	got = BrowseSQL("postgres", `we"ird`, "", false, "name", "it's", 50, 0)
	if want := `SELECT * FROM "we""ird" WHERE CAST("name" AS TEXT) ILIKE '%it''s%' ESCAPE '\' LIMIT 50 OFFSET 0`; got != want {
		t.Errorf("postgres:\n got %s\nwant %s", got, want)
	}
	if got := CountSQL("sqlite", "posts", "", ""); got != `SELECT COUNT(*) AS n FROM "posts"` {
		t.Errorf("count = %s", got)
	}
	for _, bad := range []string{"", "a;b", "x' OR '1", "../etc", "`t`"} {
		if ValidIdent(bad) {
			t.Errorf("ValidIdent(%q)", bad)
		}
	}
}

func TestQueryReadOnlyAndCredentials(t *testing.T) {
	rec := &recorder{}
	d := &Deployer{Exec: rec}
	tgt := DBTarget{Kind: "mysql", Name: "app", User: "app", Password: "s3cret"}
	_, _ = d.Query(context.Background(), tgt, "DELETE FROM users;;  ", true)
	if strings.Contains(rec.scripts[0], "s3cret") || !strings.Contains(strings.Join(rec.env[0], " "), "SKIFF_DB_PASSWORD=s3cret") {
		t.Error("the password must go through the environment, not the script")
	}
	if in := rec.stdin[0]; !strings.Contains(in, "START TRANSACTION READ ONLY;\nDELETE FROM users;\nROLLBACK;") {
		t.Errorf("read-only input = %q", in)
	}
	pg := DBTarget{Kind: "postgres", Name: "app", User: "app", Password: "x"}
	_, _ = d.Query(context.Background(), pg, "SELECT 1", true)
	if in := rec.stdin[1]; !strings.Contains(in, "BEGIN READ ONLY;\nSELECT 1;\nROLLBACK;") {
		t.Errorf("postgres input = %q", in)
	}
	lite := DBTarget{Kind: "sqlite", Domain: "app.example.com", Rel: "database/database.sqlite"}
	_, _ = d.Query(context.Background(), lite, "SELECT 1", true)
	if s := rec.scripts[2]; !strings.Contains(s, "runuser -u skiff -- sqlite3 -readonly") {
		t.Errorf("sqlite should be read-only, as the site user: %s", s)
	}
	if _, err := d.Query(context.Background(), DBTarget{Kind: "sqlite", Domain: "x", Rel: "/etc/shadow"}, "SELECT 1", true); err == nil {
		t.Error("arbitrary file accepted")
	}
	if _, err := d.Query(context.Background(), tgt, " ;; ", true); err == nil {
		t.Error("empty query accepted")
	}
	_ = bytes.MinRead
}
