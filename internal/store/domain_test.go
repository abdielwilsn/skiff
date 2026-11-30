package store

import (
	"errors"
	"testing"
)

func TestChangeSiteDomain(t *testing.T) {
	s := open(t)
	id, _ := s.CreateSite(Site{Domain: "app.krave.test", Repo: "o/r", Branch: "main", PHPVersion: "8.4"})
	_ = s.SetSiteHTTPS(id, true)
	other, _ := s.CreateSite(Site{Domain: "other.krave.test", Repo: "o/r", Branch: "main", PHPVersion: "8.4"})
	sq, _ := s.CreateBackup(Backup{Source: "sqlite:app.krave.test:database/database.sqlite", Label: "app.krave.test · database.sqlite", SiteID: &id, Reason: BackupManual, Path: "/b/1.sqlite.gz"})
	my, _ := s.CreateBackup(Backup{Source: "mysql:app_krave_test", Label: "app_krave_test", SiteID: &id, Reason: BackupManual, Path: "/b/2.sql.gz"})
	oth, _ := s.CreateBackup(Backup{Source: "sqlite:other.krave.test:db.sqlite3", Label: "other.krave.test · db.sqlite3", SiteID: &other, Reason: BackupManual, Path: "/b/3.sqlite.gz"})

	if err := s.ChangeSiteDomain(id, "app.krave.test", "other.krave.test"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("taken domain: %v", err)
	}
	if err := s.ChangeSiteDomain(id, "wrong.krave.test", "use.krave.test"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale from-domain: %v", err)
	}
	if err := s.ChangeSiteDomain(id, "app.krave.test", "use.krave.test"); err != nil {
		t.Fatal(err)
	}
	site, _ := s.Site(id)
	if site.Domain != "use.krave.test" || site.HTTPS {
		t.Errorf("site after change: %s https=%v", site.Domain, site.HTTPS)
	}
	for id, want := range map[int64][2]string{
		sq:  {"sqlite:use.krave.test:database/database.sqlite", "use.krave.test · database.sqlite"},
		my:  {"mysql:app_krave_test", "app_krave_test"},
		oth: {"sqlite:other.krave.test:db.sqlite3", "other.krave.test · db.sqlite3"},
	} {
		b, err := s.Backup(id)
		if err != nil {
			t.Fatal(err)
		}
		if b.Source != want[0] || b.Label != want[1] {
			t.Errorf("backup %d: %q / %q, want %q / %q", id, b.Source, b.Label, want[0], want[1])
		}
	}
	if _, err := s.SiteByDomain("app.krave.test"); !errors.Is(err, ErrNotFound) {
		t.Errorf("old domain still found: %v", err)
	}
}
