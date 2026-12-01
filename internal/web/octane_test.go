package web

import (
	"net/url"
	"strings"
	"testing"

	"skiff/internal/laravel"
	"skiff/internal/store"
)

// Octane is opt-in: off on new sites, refused without the confirmation, and
// only for Laravel. Turning it on starts FrankenPHP and routes index.php to
// it with PHP-FPM as the fallback; turning it off undoes both.
func TestOctaneOptIn(t *testing.T) {
	s, f := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	if site.Octane {
		t.Fatal("a new site has Octane on")
	}

	w := sitePostForm(s, withSite(s.setOctane, site.ID), url.Values{"on": {"1"}})
	if !strings.Contains(flashOf(w.Result().Cookies()), "Tick the box") || f.ran("octane:start") != 0 {
		t.Fatal("Octane turned on without the confirmation")
	}

	sitePostForm(s, withSite(s.setOctane, site.ID), url.Values{"on": {"1"}, "confirm": {"1"}})
	waitJobs(t, s)
	cur, _ := s.st.Site(site.ID)
	if !cur.Octane {
		t.Fatal("Octane not recorded")
	}
	if f.ran("octane:start --server=frankenphp --host=127.0.0.1 --port=30001 --admin-port=32001") != 1 || f.ran("frankenphp-linux-") != 1 {
		t.Error("Octane's unit or FrankenPHP's install didn't run")
	}
	var block string
	for _, in := range f.stdins {
		if strings.Contains(in, "skiff:octane begin") {
			block = in
		}
	}
	for _, want := range []string{
		`location ~ ^/index\.php(/|$) {`, "proxy_pass http://127.0.0.1:30001$request_uri;",
		"error_page 502 503 504 = @skiff_fpm;", "location @skiff_fpm {", "fastcgi_pass unix:/run/php/php8.4-fpm-skiff.sock;",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("Nginx block lacks %q", want)
		}
	}

	// A command restarts it, so cached config is picked up.
	before := f.ran("octane:start")
	s.deployer.RefreshPHP(t.Context(), nopWriter{}, cur)
	if f.ran("octane:start") != before+1 {
		t.Error("RefreshPHP didn't restart Octane")
	}

	sitePostForm(s, withSite(s.setOctane, site.ID), url.Values{"on": {"0"}})
	waitJobs(t, s)
	cur, _ = s.st.Site(site.ID)
	if cur.Octane || f.ran("disable --now 'skiff-app.example.com-octane.service'") != 1 {
		t.Error("Octane still on or not stopped")
	}

	id, _ := s.st.CreateSite(store.Site{Domain: "node.example.com", Repo: "o/n", Branch: "main", Kind: store.KindNode, PHPVersion: "8.4"})
	_ = s.st.MarkSiteDeployed(id)
	w = sitePostForm(s, withSite(s.setOctane, id), url.Values{"on": {"1"}, "confirm": {"1"}})
	if !strings.Contains(flashOf(w.Result().Cookies()), "Laravel") {
		t.Error("Octane offered to a Node site")
	}
}

// OPcache's file checks are only turned off when chosen, and then PHP-FPM
// reloads after commands and .env saves.
func TestOPcacheSwitch(t *testing.T) {
	defer laravel.SetOPcacheFrozen(false)
	s, f := newFakeServer(t)
	site := laravelSiteWithDatabases(t, s)
	s.deployer.RefreshPHP(t.Context(), nopWriter{}, site)
	if f.ran("service php8.4-fpm reload") != 0 {
		t.Error("PHP-FPM reloaded with OPcache checking files (the default)")
	}
	sitePostForm(s, s.saveTuning, url.Values{"php_workers": {"20"}, "opcache": {"1"}})
	waitJobs(t, s)
	if v, _ := s.st.Setting(keyOPcache); v != "1" || f.ran("opcache.validate_timestamps=0") != 1 {
		t.Fatalf("OPcache setting %q not applied", v)
	}
	s.deployer.RefreshPHP(t.Context(), nopWriter{}, site)
	if f.ran("service php8.4-fpm reload") != 1 {
		t.Error("PHP-FPM didn't reload after a change with OPcache not checking files")
	}
	sitePostForm(s, s.saveTuning, url.Values{"php_workers": {"20"}})
	waitJobs(t, s)
	if v, _ := s.st.Setting(keyOPcache); v != "" || laravel.OPcacheFrozen() {
		t.Error("OPcache switch didn't turn off")
	}
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }
